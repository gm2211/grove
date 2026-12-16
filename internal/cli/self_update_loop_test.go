package cli

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gm2211/grove/internal/install"
	"github.com/gm2211/grove/internal/server"
)

type fakeUpdateWorld struct {
	now       time.Time
	idle      bool
	checks    int
	checkErr  error
	installed bool // a newer grove is on disk after a check
	restarted int
	ownCopy   bool // the last check was asked to install this user's own copy
}

func (w *fakeUpdateWorld) loop(auto bool, blocked error) *autoUpdateLoop {
	l := w.loopOwn(auto, blocked, false)
	return l
}

func (w *fakeUpdateWorld) loopOwn(auto bool, blocked error, ownCopy bool) *autoUpdateLoop {
	return &autoUpdateLoop{ownCopy: ownCopy,
		name: "test", st: newSelfUpdateState(), auto: auto && blocked == nil, watchDisk: auto, blocked: blocked,
		idle: func(context.Context) bool { return w.idle },
		check: func(_ context.Context, own bool) (string, error) {
			w.checks++
			w.ownCopy = own
			if w.checkErr == nil {
				w.installed = true
			}
			return "v9.9.9", w.checkErr
		},
		installedNewer: func(context.Context) bool { return w.installed },
		restart:        func() { w.restarted++ },
		now:            func() time.Time { return w.now },
	}
}

// A request waits for the jobs to finish, then updates and restarts; it never updates under a job.
func TestRequestedUpdateWaitsForIdle(t *testing.T) {
	w := &fakeUpdateWorld{now: time.Unix(1_800_000_000, 0)}
	l := w.loop(false, nil) // update.auto: false still honours an operator's request
	ctx := context.Background()
	if l.step(ctx, true) || w.checks != 0 {
		t.Fatalf("updated while busy: checks=%d", w.checks)
	}
	if got := l.st.Report().UpdateState; got != server.UpdateStateWaiting {
		t.Fatalf("state = %q, want %q", got, server.UpdateStateWaiting)
	}
	w.now = w.now.Add(time.Minute)
	w.idle = true
	if !l.step(ctx, false) {
		t.Fatal("did not restart onto the installed update")
	}
	if w.checks != 1 || w.restarted != 1 {
		t.Fatalf("checks=%d restarted=%d, want 1 and 1", w.checks, w.restarted)
	}
	if rep := l.st.Report(); rep.CheckedAt.IsZero() {
		t.Fatal("the report does not say the look-up happened, so the control plane would keep asking")
	}
}

// With update.auto off and no request, nothing is looked up.
func TestNoRequestNoAutoDoesNothing(t *testing.T) {
	w := &fakeUpdateWorld{now: time.Unix(1_800_000_000, 0), idle: true}
	l := w.loop(false, nil)
	for i := 0; i < 5; i++ {
		l.step(context.Background(), false)
	}
	if w.checks != 0 {
		t.Fatalf("checks = %d, want 0", w.checks)
	}
}

// The request the control plane still holds until the next poll is not a second request.
func TestRequestEchoIsIgnored(t *testing.T) {
	w := &fakeUpdateWorld{now: time.Unix(1_800_000_000, 0), idle: true, checkErr: errors.New("offline")}
	l := w.loop(true, nil)
	ctx := context.Background()
	l.step(ctx, true)
	if w.checks != 1 {
		t.Fatalf("checks = %d", w.checks)
	}
	if got := l.st.Report(); got.UpdateState != server.UpdateStateFailed || got.UpdateError != "offline" {
		t.Fatalf("report = %+v, want the failure", got)
	}
	w.now = w.now.Add(30 * time.Second)
	l.step(ctx, true)
	if w.checks != 1 {
		t.Fatalf("an echoed request looked up again: checks = %d", w.checks)
	}
	w.now = w.now.Add(5 * time.Minute)
	l.step(ctx, true)
	if w.checks != 2 {
		t.Fatalf("a later request was ignored: checks = %d", w.checks)
	}
}

// A Homebrew grove can't replace itself: a request reports why instead of trying.
func TestRequestOnHomebrewReportsWhy(t *testing.T) {
	w := &fakeUpdateWorld{now: time.Unix(1_800_000_000, 0), idle: true}
	l := w.loop(true, errors.New("/opt/homebrew/Cellar/grove/0.1.70/bin/grove is Homebrew's; upgrade it with `brew upgrade grove`"))
	l.step(context.Background(), true)
	if w.checks != 0 {
		t.Fatal("tried to replace Homebrew's binary")
	}
	rep := l.st.Report()
	if rep.UpdateState != server.UpdateStateFailed || rep.UpdateError == "" || rep.CheckedAt.IsZero() {
		t.Fatalf("report = %+v", rep)
	}
}

// Each broker sync reports the grove version; an answer asking for an update nudges the loop.
func TestBrokerFetchReportsVersionAndTakesUpdateRequests(t *testing.T) {
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = append(got, r.Header.Get(server.GroveVersionHeader)+"|"+r.Header.Get(server.GroveUpdateModeHeader))
		w.Write([]byte(`{"entries":[],"updateGrove":true}`))
	}))
	defer srv.Close()
	st := newSelfUpdateState()
	st.update(func(r *server.GroveReport) { r.Version, r.UpdateMode = "0.1.75", server.UpdateModeAuto })
	fetch := brokerFetch(srv.URL, time.Time{}, func(context.Context) (string, error) { return "t", nil }, nil, st, nil)
	if _, err := fetch(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0] != "0.1.75|auto" {
		t.Fatalf("reported %v", got)
	}
	select {
	case <-st.nudge:
	default:
		t.Fatal("updateGrove did not nudge the self-update loop")
	}
}

// A Homebrew worker this user can't upgrade: the hourly round leaves it alone, and an operator's
// request installs this user's own copy instead.
func TestRequestOnHomebrewInstallsOwnCopy(t *testing.T) {
	w := &fakeUpdateWorld{now: time.Unix(1_800_000_000, 0), idle: true}
	brew := errors.New("/opt/homebrew/Cellar/grove/0.1.74/bin/grove is Homebrew's; upgrade it with `brew upgrade grove`")
	l := w.loopOwn(true, brew, true)
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		w.now = w.now.Add(2 * time.Hour)
		l.step(ctx, false)
	}
	if w.checks != 0 {
		t.Fatalf("the hourly round replaced a Homebrew grove on its own: checks = %d", w.checks)
	}
	l.step(ctx, true)
	if w.checks != 1 || !w.ownCopy {
		t.Fatalf("checks = %d ownCopy = %v, want one check into this user's own copy", w.checks, w.ownCopy)
	}
	if w.restarted != 1 {
		t.Fatalf("restarted = %d", w.restarted)
	}
}

// When the daemons still run Homebrew's grove after the own copy is installed, the report says
// what the operator does about it.
func TestOwnCopyStrandedIsReported(t *testing.T) {
	w := &fakeUpdateWorld{now: time.Unix(1_800_000_000, 0), idle: true}
	l := w.loopOwn(true, errors.New("Homebrew's"), true)
	l.installedNewer = func(context.Context) bool { return false }
	l.stranded = func(context.Context) string { return "run `grove doctor --fix`" }
	l.step(context.Background(), true)
	if rep := l.st.Report(); rep.UpdateState != server.UpdateStateFailed || rep.UpdateError != "run `grove doctor --fix`" {
		t.Fatalf("report = %+v", rep)
	}
}

type versionRunner map[string]string

func (r versionRunner) runner() *install.FakeRunner {
	f := install.NewFakeRunner()
	for path, v := range r {
		f.Script(path+" --version", install.FakeResult{Stdout: "grove version " + v + "\n"})
	}
	return f
}

// A worker installs only the version whose turn has come, unless an operator asks; the control
// plane not even then. A control plane that orders no updates changes nothing.
func TestMayInstallWaitsForTheTurn(t *testing.T) {
	for name, c := range map[string]struct {
		turn          string
		asked, strict bool
		want          bool
	}{
		"no order":                          {"", false, false, true},
		"hold":                              {server.GroveHold, false, false, false},
		"its turn":                          {"0.2.0", false, false, true},
		"turn for another version":          {"0.1.9", false, false, false},
		"hold, but an operator asks":        {server.GroveHold, true, false, true},
		"control plane, an operator asks":   {"0.1.9", true, true, false},
		"control plane, the proven version": {"0.2.0", false, true, true},
	} {
		st := newSelfUpdateState()
		st.strict = c.strict
		st.Turn(c.turn)
		if c.asked {
			st.Request()
		}
		if got := st.mayInstall("v0.2.0"); got != c.want {
			t.Errorf("%s: may install = %t", name, got)
		}
		st.answered()
		if !c.strict && c.turn == server.GroveHold && st.mayInstall("v0.2.0") {
			t.Errorf("%s: an answered request still skips the order", name)
		}
	}
}

// While held, the control plane neither looks for an update nor restarts onto a grove its own
// machine's worker installed: they share one binary.
func TestHeldControlPlaneStaysOnItsVersion(t *testing.T) {
	w := &fakeUpdateWorld{now: time.Unix(1_800_000_000, 0), idle: true, installed: true}
	l := w.loop(true, nil)
	held := true
	l.hold = func() bool { return held }
	if l.step(context.Background(), true) || w.restarted != 0 || w.checks != 0 {
		t.Fatalf("held: %d restarts, %d look-ups", w.restarted, w.checks)
	}
	held = false
	w.now = w.now.Add(autoUpdateTick)
	if !l.step(context.Background(), false) || w.restarted != 1 {
		t.Fatalf("not restarted once released: %d", w.restarted)
	}
}

// A newer grove someone else put on disk is checked too: one that refuses this machine's settings
// never replaces the process that runs, and the reason is reported.
func TestNoRestartOntoAGroveThatRefusesTheSettings(t *testing.T) {
	w := &fakeUpdateWorld{now: time.Unix(1_800_000_000, 0), idle: true, installed: true}
	l := w.loop(true, nil)
	refusal := errors.New("invalid fleet")
	l.preflight = func(context.Context) error { return refusal }
	if l.step(context.Background(), false) || w.restarted != 0 {
		t.Fatalf("restarted onto it: %d", w.restarted)
	}
	if r := l.st.Report(); r.UpdateState != server.UpdateStateFailed || !strings.Contains(r.UpdateError, "invalid fleet") {
		t.Fatalf("report = %+v", r)
	}
	refusal = nil
	l.preflight = func(context.Context) error { return refusal }
	w.now = w.now.Add(autoUpdateTick)
	if !l.step(context.Background(), false) || w.restarted != 1 {
		t.Fatalf("not restarted once it accepts them: %d", w.restarted)
	}
}

package cli

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gm2211/grove/internal/install"
	"github.com/gm2211/grove/internal/server"
)

type tsWorld struct {
	info    install.TailscaleInfo
	idle    bool
	applies int
	blocked string
	err     error
}

func newTSLoop(w *tsWorld) *tailscaleLoop {
	clock := time.Date(2026, 12, 12, 21, 0, 0, 0, time.UTC)
	return &tailscaleLoop{
		st:      newTailscaleState(),
		idle:    func(context.Context) bool { return w.idle },
		inspect: func(context.Context) (install.TailscaleInfo, error) { return w.info, nil },
		latest:  func(context.Context) (string, error) { return "1.106.5", nil },
		blocked: func(install.TailscaleInfo) string { return w.blocked },
		apply: func(context.Context, install.TailscaleInfo) (string, error) {
			w.applies++
			if w.err != nil {
				return "", w.err
			}
			w.info.Version = "1.106.5"
			return "Tailscale 1.106.4 -> 1.106.5 (homebrew)", nil
		},
		now:      func() time.Time { clock = clock.Add(time.Second); return clock },
		backPoll: time.Millisecond,
	}
}

func TestTailscaleLoop_ReportsThenUpdatesOnlyWhenAskedAndIdle(t *testing.T) {
	w := &tsWorld{info: install.TailscaleInfo{Variant: install.TailscaleHomebrew, Version: "1.106.4", BackendState: "Running", ControlLatest: ""}}
	l := newTSLoop(w)
	ctx := context.Background()
	l.step(ctx, false)
	rep := l.st.Report()
	if rep.Version != "1.106.4" || rep.Latest != "1.106.5" || !rep.UpdateAvailable() || w.applies != 0 {
		t.Fatalf("report = %+v, applies %d", rep, w.applies)
	}
	// Asked while a job uses the broker: it waits.
	l.step(ctx, true)
	if w.applies != 0 || l.st.Report().UpdateState != server.UpdateStateWaiting {
		t.Fatalf("updated under a job: applies %d, %+v", w.applies, l.st.Report())
	}
	w.idle = true
	l.step(ctx, false)
	rep = l.st.Report()
	if w.applies != 1 || rep.Version != "1.106.5" || rep.UpdateState != server.UpdateStateCurrent || rep.CheckedAt.IsZero() || rep.UpdateResult == "" {
		t.Fatalf("after the update: applies %d, %+v", w.applies, rep)
	}
	// Once only.
	l.step(ctx, false)
	if w.applies != 1 {
		t.Fatalf("updated again unasked: %d", w.applies)
	}
}

func TestTailscaleLoop_BlockedOrFailedSaysWhy(t *testing.T) {
	w := &tsWorld{info: install.TailscaleInfo{Variant: install.TailscaleAppStore, Version: "1.106.4"}, idle: true,
		blocked: "the Mac App Store build updates only through the App Store"}
	l := newTSLoop(w)
	l.step(context.Background(), true)
	rep := l.st.Report()
	if w.applies != 0 || rep.UpdateState != server.UpdateStateFailed || rep.UpdateError != w.blocked || rep.UpdateBlocked != w.blocked {
		t.Fatalf("blocked: applies %d, %+v", w.applies, rep)
	}

	w2 := &tsWorld{info: install.TailscaleInfo{Variant: install.TailscaleStandalone, Version: "1.106.4"}, idle: true, err: errors.New("pkg not signed by Tailscale")}
	l2 := newTSLoop(w2)
	l2.step(context.Background(), true)
	if rep := l2.st.Report(); rep.UpdateState != server.UpdateStateFailed || rep.UpdateError != "pkg not signed by Tailscale" || rep.CheckedAt.IsZero() {
		t.Fatalf("failed: %+v", rep)
	}
}

func TestTailscaleBlocked_NamesTheOneFix(t *testing.T) {
	if got := tailscaleBlocked("darwin", install.TailscaleInfo{Variant: install.TailscaleAppStore}, install.Options{}); got == "" {
		t.Fatal("App Store build not blocked")
	}
	// With no root helper, the standalone app needs one, named with its fix.
	has, lacks := rootHelperUpdatesTailscale, rootHelperLacksTailscale
	t.Cleanup(func() { rootHelperUpdatesTailscale, rootHelperLacksTailscale = has, lacks })
	none := func(install.Options) bool { return false }
	rootHelperUpdatesTailscale, rootHelperLacksTailscale = none, none
	if got := tailscaleBlocked("darwin", install.TailscaleInfo{Variant: install.TailscaleStandalone}, install.Options{}); got == "" {
		t.Fatal("standalone with no root helper not blocked")
	}
}

func TestDoctorFixHint_NamesThisGroveByPathAndAccount(t *testing.T) {
	h := doctorFixHint()
	exe, _ := os.Executable()
	if r, err := filepath.EvalSymlinks(exe); err == nil {
		exe = r
	}
	if !strings.Contains(h, "doctor --fix") || !strings.Contains(h, shellWord(exe)) {
		t.Fatalf("hint %q doesn't name %s", h, exe)
	}
	if os.Geteuid() != 0 && !strings.Contains(h, "sudo -iu "+shellWord(currentAccount())+" ") {
		t.Fatalf("hint %q doesn't run as %s", h, currentAccount())
	}
	if got := shellWord("/Users/a b/grove"); got != `'/Users/a b/grove'` {
		t.Fatalf("shellWord = %s", got)
	}
}

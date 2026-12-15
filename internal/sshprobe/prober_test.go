package sshprobe

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"
)

const checkLink = "https://login.tailscale.com/a/0123456789abcdef"

type call struct {
	name string
	args []string
}

type fakeRunner struct {
	mu     sync.Mutex
	calls  []call
	stdout string
	stderr string
	err    error
	block  chan struct{} // when set, Run waits for it (or ctx)
}

func (f *fakeRunner) Run(ctx context.Context, name string, args ...string) (string, string, error) {
	f.mu.Lock()
	f.calls = append(f.calls, call{name, append([]string(nil), args...)})
	out, errOut, err, block := f.stdout, f.stderr, f.err, f.block
	f.mu.Unlock()
	if block != nil {
		select {
		case <-block:
		case <-ctx.Done():
			return out, errOut, ctx.Err()
		}
	}
	return out, errOut, err
}

func (f *fakeRunner) n() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

const id1, id2, id3 = "11111111111111111111111111111111", "22222222222222222222222222222222", "33333333333333333333333333333333"

func newProber(r Runner) (*Prober, *clock) {
	c := &clock{t: time.Date(2026, 12, 15, 9, 0, 0, 0, time.UTC)}
	return &Prober{
		Bin:    func() (string, error) { return "/opt/homebrew/bin/tailscale", nil },
		Runner: r,
		Self:   func(a netip.Addr) bool { return a == netip.MustParseAddr("100.64.0.1") },
		Now:    c.now,
	}, c
}

func TestClassify_EveryObservedOutput(t *testing.T) {
	exit1 := errors.New("exit status 1")
	for _, tc := range []struct {
		name     string
		out      string
		err      error
		timedOut bool
		status   string
		contains string
	}{
		{"exit 0", "", nil, false, StatusOK, "connected"},
		{"policy", `tailscale: tailnet policy does not permit you to SSH as user "server"`, exit1, false, StatusPolicy, "policy"},
		{"no such account", `tailscale: failed to look up local user "argos"`, exit1, false, StatusNoAccount, "local user"},
		{"ssh off", "ssh: connect to host 100.64.0.5 port 22: Connection refused", exit1, false, StatusOff, "connection refused"},
		{"check mode, killed", "# Tailscale SSH requires an additional check.\n# To authenticate, visit: " + checkLink + "\n", errors.New("signal: killed"), true, StatusCheck, "approve"},
		{"check mode, no timeout flag", "# Tailscale SSH requires an additional check.\n" + checkLink, exit1, false, StatusCheck, "approve"},
		{"check mode wins over a timeout", "# Tailscale SSH requires an additional check.", context.DeadlineExceeded, true, StatusCheck, "approve"},
		{"timeout", "", context.DeadlineExceeded, true, StatusFailed, "no answer in 15s"},
		{"anything else", "weird\nsecond line", exit1, false, StatusFailed, "weird"},
		{"no output at all", "", exit1, false, StatusFailed, "ssh failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			status, detail := Classify(tc.out, tc.err, tc.timedOut, 15*time.Second)
			if status != tc.status || !strings.Contains(strings.ToLower(detail), strings.ToLower(tc.contains)) {
				t.Fatalf("got (%s, %q), want %s containing %q", status, detail, tc.status, tc.contains)
			}
			if strings.Contains(detail, "login.tailscale.com") || strings.Contains(detail, "://") {
				t.Fatalf("the link is in the detail: %q", detail)
			}
		})
	}
}

func TestClassify_FailedKeepsOnlyAPrintableFirstLineWithoutLinks(t *testing.T) {
	long := strings.Repeat("x", 500)
	_, detail := Classify("\n\x1b[31mboom\x00 é "+checkLink+" visit login.tailscale.com/a/1 \n"+long, errors.New("e"), false, time.Second)
	if strings.Contains(detail, "tailscale.com") || strings.Contains(detail, "://") || strings.ContainsAny(detail, "\x1b\x00\n") {
		t.Fatalf("detail = %q", detail)
	}
	for _, r := range detail {
		if r < 0x20 || r > 0x7e {
			t.Fatalf("non-printable %q in %q", r, detail)
		}
	}
	if !strings.Contains(detail, "boom") {
		t.Fatalf("detail = %q", detail)
	}
	_, detail = Classify(long, errors.New("e"), false, time.Second)
	if len(detail) != 200 {
		t.Fatalf("len = %d", len(detail))
	}
	// A first line that is only a link is skipped, not returned.
	_, detail = Classify(checkLink+"\nreal problem", errors.New("e"), false, time.Second)
	if detail != "real problem" {
		t.Fatalf("detail = %q", detail)
	}
}

func TestFixFor(t *testing.T) {
	if got := FixFor(Result{Status: StatusPolicy, Account: "argos"}); got != "in https://login.tailscale.com/admin/acls add \"argos\" to `users` in the `ssh` rule that lets the control plane reach this Mac" {
		t.Fatalf("policy fix: %q", got)
	}
	if got := FixFor(Result{Status: StatusOff}); got != "sudo grove doctor --fix" {
		t.Fatalf("off fix: %q", got)
	}
	for _, s := range []string{StatusOK, StatusCheck, StatusSelf, StatusUnavailable, StatusBusy} {
		if got := FixFor(Result{Status: s}); got != "" {
			t.Errorf("%s has a fix %q", s, got)
		}
	}
}

func TestRequest_RunsTheFixedCommandOnTheBoundAddress(t *testing.T) {
	fr := &fakeRunner{}
	p, _ := newProber(fr)
	res := p.Run(context.Background(), "mac-1", "argos", "100.64.7.7", id1)
	if !res.Done || res.Status != StatusOK || res.Account != "argos" || res.ID != id1 {
		t.Fatalf("res = %+v", res)
	}
	want := []string{"ssh", "argos@100.64.7.7", "-o", "BatchMode=yes", "-o", "ForwardAgent=no", "-o", "ClearAllForwardings=yes", "true"}
	if len(fr.calls) != 1 || fr.calls[0].name != "/opt/homebrew/bin/tailscale" || strings.Join(fr.calls[0].args, " ") != strings.Join(want, " ") {
		t.Fatalf("calls = %+v", fr.calls)
	}
	if got, _, ok := p.Latest("mac-1"); !ok || got.Status != StatusOK {
		t.Fatalf("latest = %+v %v", got, ok)
	}
	if _, _, ok := p.Latest("mac-2"); ok {
		t.Fatal("another worker has a result")
	}
}

func TestRequest_AccountInjectionIsRefused(t *testing.T) {
	for _, acct := range []string{"-oProxyCommand=x", "a b", "root", "", "Argos", "a@b", "a;b", "$(id)", "a\nb", "-x", "1abc", strings.Repeat("a", 33), "argós", "a/b", "..", "a:b"} {
		fr := &fakeRunner{}
		p, _ := newProber(fr)
		res := p.Run(context.Background(), "mac-1", acct, "100.64.7.7", id1)
		if res.Status != StatusUnavailable || !res.Done || fr.n() != 0 {
			t.Errorf("account %q: res=%+v calls=%d", acct, res, fr.n())
		}
		if res.Account != "" {
			t.Errorf("account %q was echoed back: %+v", acct, res)
		}
	}
	for _, ok := range []string{"argos", "_ci", "a.b-c_d", "server", strings.Repeat("a", 32)} {
		if !ValidAccount(ok) {
			t.Errorf("%q refused", ok)
		}
	}
}

func TestRequest_AddressMustBeAVerifiedTailnetAddress(t *testing.T) {
	for _, addr := range []string{"", "mac-1", "192.168.1.5", "8.8.8.8", "100.64.7.7 -oProxyCommand=x", "-oProxyCommand=x", "100.64.7.7/32", "fe80::1%en0", "100.128.0.1", "[fd7a:115c:a1e0::1]", "::"} {
		fr := &fakeRunner{}
		p, _ := newProber(fr)
		res := p.Run(context.Background(), "mac-1", "argos", addr, id1)
		if res.Status != StatusUnavailable || fr.n() != 0 {
			t.Errorf("address %q: res=%+v calls=%d", addr, res, fr.n())
		}
	}
	for _, addr := range []string{"100.64.0.2", "100.127.255.254", "fd7a:115c:a1e0::5", "::ffff:100.100.1.1"} {
		fr := &fakeRunner{}
		p, _ := newProber(fr)
		res := p.Run(context.Background(), "mac-1", "argos", addr, id1)
		if res.Status != StatusOK || fr.n() != 1 {
			t.Errorf("address %q: res=%+v calls=%d", addr, res, fr.n())
		}
	}
}

func TestRequest_ControlPlanesOwnMacIsSkipped(t *testing.T) {
	fr := &fakeRunner{}
	p, _ := newProber(fr)
	res := p.Run(context.Background(), "cp-mac", "argos", "100.64.0.1", id1)
	if res.Status != StatusSelf || !res.Done || fr.n() != 0 {
		t.Fatalf("res=%+v calls=%d", res, fr.n())
	}
	// Loopback is the same machine, whatever Self says; nil Self treats only loopback so.
	p.Self = nil
	if res := p.Run(context.Background(), "cp-mac", "argos", "127.0.0.1", id2); res.Status != StatusSelf || fr.n() != 0 {
		t.Fatalf("loopback: %+v", res)
	}
}

func TestRequest_NoTailscaleCLIIsUnavailableNotFailed(t *testing.T) {
	fr := &fakeRunner{}
	p, _ := newProber(fr)
	p.Bin = func() (string, error) { return "", errors.New("not found") }
	res := p.Run(context.Background(), "mac-1", "argos", "100.64.7.7", id1)
	if res.Status != StatusUnavailable || res.Failed() || res.Fix != "" {
		t.Fatalf("res = %+v", res)
	}
	if (&Prober{}).Request("w", "argos", "100.64.7.7", id1).Status != StatusUnavailable {
		t.Fatal("a zero prober ran something")
	}
}

func TestRequest_ResultsNeverCarryTheCheckLink(t *testing.T) {
	var logs bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(old) })
	fr := &fakeRunner{stderr: "# Tailscale SSH requires an additional check.\n# To authenticate, visit: " + checkLink + "\n", err: errors.New("signal: killed")}
	p, _ := newProber(fr)
	res := p.Run(context.Background(), "mac-1", "argos", "100.64.7.7", id1)
	if res.Status != StatusCheck {
		t.Fatalf("res = %+v", res)
	}
	got, _, _ := p.Latest("mac-1")
	for _, s := range []string{res.Detail, res.Fix, got.Detail, got.Fix, logs.String()} {
		if strings.Contains(s, "0123456789abcdef") || strings.Contains(s, "login.tailscale.com/a/") {
			t.Fatalf("the link leaked: %q", s)
		}
	}
	// A failure whose text carries a link doesn't either.
	fr2 := &fakeRunner{stderr: "boom " + checkLink, err: errors.New("exit status 1")}
	p2, _ := newProber(fr2)
	res = p2.Run(context.Background(), "mac-1", "argos", "100.64.7.7", id1)
	if res.Status != StatusFailed || strings.Contains(res.Detail, "0123456789abcdef") {
		t.Fatalf("res = %+v", res)
	}
}

func TestRequest_DedupeInFlightAndRateLimit(t *testing.T) {
	block := make(chan struct{})
	fr := &fakeRunner{block: block}
	p, clk := newProber(fr)

	first := p.Request("mac-1", "argos", "100.64.7.7", id1)
	if first.Done {
		t.Fatalf("a run in flight reads done: %+v", first)
	}
	// The same id is the same run; another id while one runs is busy, and never starts one.
	if again := p.Request("mac-1", "argos", "100.64.7.7", id1); again.Done {
		t.Fatalf("again = %+v", again)
	}
	if busy := p.Request("mac-1", "argos", "100.64.7.7", id2); busy.Status != StatusBusy || !busy.Done {
		t.Fatalf("busy = %+v", busy)
	}
	// Another worker is its own.
	other := p.Request("mac-2", "argos", "100.64.7.8", id3)
	if other.Done {
		t.Fatalf("other worker = %+v", other)
	}
	close(block)
	waitDone := func(worker, id string) Result {
		t.Helper()
		for i := 0; i < 200; i++ {
			if r := p.Request(worker, "argos", "100.64.7.7", id); r.Done {
				return r
			}
			time.Sleep(5 * time.Millisecond)
		}
		t.Fatal("never finished")
		return Result{}
	}
	if r := waitDone("mac-1", id1); r.Status != StatusOK {
		t.Fatalf("r = %+v", r)
	}
	if fr.n() != 2 {
		t.Fatalf("ran %d times, want one per worker", fr.n())
	}
	// An answered id is never rerun, however long afterwards.
	clk.add(10 * time.Minute)
	if r := p.Request("mac-1", "argos", "100.64.7.7", id1); r.Status != StatusOK || fr.n() != 2 {
		t.Fatalf("rerun: %+v calls=%d", r, fr.n())
	}
	// Within the minute, a new id gets the answer just reached, not a new run (setup right after
	// verify), and a busy answer only when there is none.
	const id5 = "55555555555555555555555555555555"
	// A refused id stays refused.
	if r := p.Request("mac-1", "argos", "100.64.7.7", id2); r.Status != StatusBusy {
		t.Fatalf("a refused id was rerun: %+v", r)
	}
	r2 := p.Run(context.Background(), "mac-1", "argos", "100.64.7.7", id5)
	if !r2.Done || r2.ID != id5 || r2.Status != StatusOK || fr.n() != 3 {
		t.Fatalf("after 10 minutes a new id must run: %+v calls=%d", r2, fr.n())
	}
	clk.add(20 * time.Second)
	r3 := p.Request("mac-1", "argos", "100.64.7.7", id3)
	if r3.ID != id3 || r3.Status != StatusOK || !r3.Done || fr.n() != 3 {
		t.Fatalf("within a minute: %+v calls=%d", r3, fr.n())
	}
	// After a minute, a new run is allowed.
	clk.add(time.Minute)
	if r := p.Run(context.Background(), "mac-1", "argos", "100.64.7.7", "44444444444444444444444444444444"); !r.Done || fr.n() != 4 {
		t.Fatalf("calls=%d %+v", fr.n(), r)
	}
}

func TestRequest_AFailedRunMayBeRepeatedSoonerButNotImmediately(t *testing.T) {
	fr := &fakeRunner{stderr: `tailscale: tailnet policy does not permit you to SSH as user "argos"`, err: errors.New("exit status 1")}
	p, clk := newProber(fr)
	if r := p.Run(context.Background(), "mac-1", "argos", "100.64.7.7", id1); r.Status != StatusPolicy || !r.Failed() || r.Fix == "" {
		t.Fatalf("r = %+v", r)
	}
	clk.add(5 * time.Second)
	if r := p.Run(context.Background(), "mac-1", "argos", "100.64.7.7", id2); r.Status != StatusPolicy || fr.n() != 1 {
		t.Fatalf("too soon: %+v calls=%d", r, fr.n())
	}
	clk.add(20 * time.Second)
	fr.mu.Lock()
	fr.stderr, fr.err = "", nil
	fr.mu.Unlock()
	if r := p.Run(context.Background(), "mac-1", "argos", "100.64.7.7", id3); r.Status != StatusOK || fr.n() != 2 {
		t.Fatalf("after the fix: %+v calls=%d", r, fr.n())
	}
}

func TestRequest_TimeoutAndMemory(t *testing.T) {
	fr := &fakeRunner{block: make(chan struct{})}
	p, clk := newProber(fr)
	p.Timeout = 20 * time.Millisecond
	r := p.Run(context.Background(), "mac-1", "argos", "100.64.7.7", id1)
	if r.Status != StatusFailed || !strings.Contains(r.Detail, "no answer in") {
		t.Fatalf("r = %+v", r)
	}
	clk.add(2 * time.Hour)
	if _, _, ok := p.Latest("mac-1"); ok {
		t.Fatal("a result outlived its hour")
	}
}

func TestExecRunner_StopsAtTheCheckNoticeAndHidesNothingElse(t *testing.T) {
	// A shell stands in for tailscale: it prints the check notice and then waits.
	out, errOut, err := ExecRunner{}.Run(context.Background(), "/bin/sh", "-c", "echo '# Tailscale SSH requires an additional check.' >&2; sleep 30")
	if err == nil && out == "" && errOut == "" {
		t.Fatal("no output")
	}
	status, detail := Classify(out+"\n"+errOut, err, false, time.Second)
	if status != StatusCheck {
		t.Fatalf("status = %s (%q, %q, %v)", status, out, errOut, err)
	}
	if strings.Contains(detail, "://") {
		t.Fatalf("detail = %q", detail)
	}
	if _, _, err := (ExecRunner{}).Run(context.Background(), "/bin/sh", "-c", "exit 3"); err == nil {
		t.Fatal("a failing command reported success")
	}
	if _, _, err := (ExecRunner{}).Run(context.Background(), "/bin/sh", "-c", "true"); err != nil {
		t.Fatalf("true: %v", err)
	}
}

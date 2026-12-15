package install

import (
	"bytes"
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/gm2211/grove/internal/sshprobe"
)

const sshTestLink = "https://login.tailscale.com/a/0123456789abcdef"

func (h *joinHarness) reportSSH(res *sshprobe.Result) {
	h.t.Helper()
	if err := WriteNotJoinedReport(h.dir+"/not-joined.json", nil, nil, nil, nil, res, h.now); err != nil {
		h.t.Fatal(err)
	}
}

// sshOpts is a worker Mac whose CLI is Homebrew's, whatever OS the test runs on.
func sshOpts(h *joinHarness, bin string) Options {
	return Options{GOOS: "darwin", Home: h.dir, User: "argos", Hostname: "mac-1.tail1234.ts.net",
		Exists:   func(string) bool { return false },
		LookPath: func(string) (string, error) { return bin, nil }}
}

const brewTailscale = "/opt/homebrew/bin/tailscale"

// answer makes the control plane answer the request the broker is waiting on, with res.
func answer(h *joinHarness, w JoinWait, res sshprobe.Result) func(time.Time) {
	return func(time.Time) {
		req, err := ReadWorkerRequest(w.RequestPath)
		if err != nil {
			return
		}
		if !req.SSH || req.Rejoin || req.Probe || req.HeaderValue() != "ssh="+req.ID {
			h.t.Errorf("request = %+v", req)
		}
		r := res
		r.ID, r.Done = req.ID, true
		h.reportSSH(&r)
	}
}

func TestVerifyTailscaleSSH_PrintsOneLinePerOutcome(t *testing.T) {
	policyFix := sshprobe.FixFor(sshprobe.Result{Status: sshprobe.StatusPolicy, Account: "argos"})
	for _, tc := range []struct {
		name    string
		res     sshprobe.Result
		wantErr bool
		want    []string
		notWant []string
	}{
		{"ok", sshprobe.Result{Status: sshprobe.StatusOK, Account: "argos"}, false,
			[]string{"✓ the control plane can `tailscale ssh argos@mac-1`"}, []string{"✗", "fix:"}},
		{"check mode counts as working, with a warning", sshprobe.Result{Status: sshprobe.StatusCheck, Account: "argos"}, false,
			[]string{"! `tailscale ssh argos@mac-1` works after approval"}, []string{"✗", "✓", sshTestLink}},
		{"policy", sshprobe.Result{Status: sshprobe.StatusPolicy, Account: "argos", Detail: "the tailnet policy does not let the control plane SSH as this account", Fix: policyFix}, true,
			[]string{"✗ the control plane cannot `tailscale ssh argos@mac-1`", "fix: in https://login.tailscale.com/admin/acls add \"argos\" to `users` in the `ssh` rule that lets the control plane reach this Mac"}, []string{"✓"}},
		{"off", sshprobe.Result{Status: sshprobe.StatusOff, Account: "argos", Detail: "connection refused", Fix: "sudo grove doctor --fix"}, true,
			[]string{"✗", "fix: sudo grove doctor --fix"}, nil},
		{"no account, fix filled in when the control plane sent none", sshprobe.Result{Status: sshprobe.StatusNoAccount, Account: "argos"}, true,
			[]string{"✗", "fix: run `grove setup` on this Mac again, as the account the worker runs as (\"argos\" is not a local account on it)"}, nil},
		{"failed", sshprobe.Result{Status: sshprobe.StatusFailed, Account: "argos", Detail: "no answer in 15s"}, true,
			[]string{"✗", "no answer in 15s", "fix: sudo grove doctor --fix"}, nil},
		{"self", sshprobe.Result{Status: sshprobe.StatusSelf}, false, []string{"- this Mac runs the control plane itself"}, []string{"✗", "✓"}},
		{"unavailable is not proven, not failed", sshprobe.Result{Status: sshprobe.StatusUnavailable, Detail: "the control plane has no tailscale CLI to ssh with"}, false,
			[]string{"! `tailscale ssh", "is not proven: the control plane has no tailscale CLI"}, []string{"✗"}},
		{"busy", sshprobe.Result{Status: sshprobe.StatusBusy, Detail: "a test for this worker is already running"}, false, []string{"is not proven"}, []string{"✗"}},
		{"a status a newer control plane invented", sshprobe.Result{Status: "from-the-future"}, false, []string{"is not proven"}, []string{"✗"}},
		{"a link in the control plane's words is dropped", sshprobe.Result{Status: sshprobe.StatusFailed, Account: "argos", Detail: "visit " + sshTestLink + " now\x1b[31m", Fix: "open " + sshTestLink}, true,
			[]string{"✗", "fix: sudo grove doctor --fix"}, []string{"0123456789abcdef", "\x1b", "open "}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newJoinHarness(t)
			w := h.wait("")
			h.tick = answer(h, w, tc.res)
			var out bytes.Buffer
			err := VerifyTailscaleSSH(context.Background(), sshOpts(h, brewTailscale), &out, w)
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v\n%s", err, out.String())
			}
			for _, want := range tc.want {
				if !strings.Contains(out.String(), want) {
					t.Errorf("output lacks %q:\n%s", want, out.String())
				}
			}
			for _, not := range tc.notWant {
				if not != "" && strings.Contains(out.String(), not) {
					t.Errorf("output has %q:\n%s", not, out.String())
				}
			}
			if _, err := os.Stat(w.RequestPath); err != nil {
				t.Errorf("the broker deletes the answered request, not this: %v", err)
			}
		})
	}
}

func TestVerifyTailscaleSSH_WaitsThroughProgressAndIgnoresOtherIDs(t *testing.T) {
	h := newJoinHarness(t)
	w := h.wait("")
	n := 0
	h.tick = func(time.Time) {
		req, err := ReadWorkerRequest(w.RequestPath)
		if err != nil {
			return
		}
		n++
		switch n {
		case 1:
			h.reportSSH(&sshprobe.Result{ID: "ffffffffffffffffffffffffffffffff", Done: true, Status: sshprobe.StatusPolicy})
		case 2:
			h.reportSSH(&sshprobe.Result{ID: req.ID})
		default:
			h.reportSSH(&sshprobe.Result{ID: req.ID, Done: true, Status: sshprobe.StatusOK, Account: "argos"})
		}
	}
	var out bytes.Buffer
	if err := VerifyTailscaleSSH(context.Background(), sshOpts(h, brewTailscale), &out, w); err != nil || n != 3 {
		t.Fatalf("err=%v n=%d\n%s", err, n, out.String())
	}
	if !strings.Contains(out.String(), "✓") {
		t.Fatal(out.String())
	}
}

// A control plane older than this grove never answers: a warning after the short wait, not a
// failure, and the request file doesn't stay behind.
func TestVerifyTailscaleSSH_OlderControlPlaneOnlyWarns(t *testing.T) {
	h := newJoinHarness(t)
	w := h.wait("")
	slept := time.Duration(0)
	base := w.Sleep
	w.Sleep = func(ctx context.Context, d time.Duration) error { slept += d; return base(ctx, d) }
	var out bytes.Buffer
	if err := VerifyTailscaleSSH(context.Background(), sshOpts(h, brewTailscale), &out, w); err != nil {
		t.Fatalf("an older control plane failed the check: %v", err)
	}
	if !strings.Contains(out.String(), "! the control plane did not answer in 45s") || strings.Contains(out.String(), "✗") {
		t.Fatalf("output:\n%s", out.String())
	}
	if slept > 50*time.Second {
		t.Fatalf("waited %s, want about 45s", slept)
	}
	if _, err := os.Stat(w.RequestPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the unanswered request was left for the broker to resend forever: %v", err)
	}
}

// A control plane that started but never finished is also only a warning, after the whole wait.
func TestVerifyTailscaleSSH_UnfinishedRunWarnsAfterTheWholeWait(t *testing.T) {
	h := newJoinHarness(t)
	w := h.wait("")
	h.tick = func(time.Time) {
		if req, err := ReadWorkerRequest(w.RequestPath); err == nil {
			h.reportSSH(&sshprobe.Result{ID: req.ID})
		}
	}
	var out bytes.Buffer
	start := h.now
	if err := VerifyTailscaleSSH(context.Background(), sshOpts(h, brewTailscale), &out, w); err != nil {
		t.Fatalf("err = %v", err)
	}
	if h.now.Sub(start) < 3*time.Minute || !strings.Contains(out.String(), "did not finish") {
		t.Fatalf("waited %s:\n%s", h.now.Sub(start), out.String())
	}
}

// Tailscale's macOS app can't run the SSH server: fail directly with the action, ask nobody.
func TestVerifyTailscaleSSH_AppBuildFailsWithoutAsking(t *testing.T) {
	h := newJoinHarness(t)
	w := h.wait("")
	var out bytes.Buffer
	err := VerifyTailscaleSSH(context.Background(), sshOpts(h, tailscaleStandaloneBinary), &out, w)
	if err == nil {
		t.Fatalf("an app build passed\n%s", out.String())
	}
	if !strings.Contains(out.String(), "✗ the control plane cannot `tailscale ssh argos@mac-1`") || !strings.Contains(out.String(), "fix: "+tailscaleSSHAppFix) {
		t.Fatalf("output:\n%s", out.String())
	}
	if _, err := os.Stat(w.RequestPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the control plane was asked: %v", err)
	}
	if !h.now.Equal(time.Date(2026, 12, 13, 9, 0, 0, 0, time.UTC)) {
		t.Fatal("it waited for an answer")
	}
}

func TestVerifyTailscaleSSH_OnlyOnMacs(t *testing.T) {
	h := newJoinHarness(t)
	o := sshOpts(h, brewTailscale)
	o.GOOS = "linux"
	var out bytes.Buffer
	if err := VerifyTailscaleSSH(context.Background(), o, &out, h.wait("")); err != nil || out.Len() != 0 {
		t.Fatalf("linux: %v %q", err, out.String())
	}
}

func TestVerifyTailscaleSSH_RequestIsOnlyTheIDAndTheKind(t *testing.T) {
	if (WorkerRequest{ID: "00000000000000000000000000000001", SSH: true}).HeaderValue() != "ssh=00000000000000000000000000000001" {
		t.Fatal("header")
	}
	if (WorkerRequest{ID: "00000000000000000000000000000001", Rejoin: true, Probe: true, SSH: true}).HeaderValue() !=
		"rejoin=00000000000000000000000000000001,probe=00000000000000000000000000000001,ssh=00000000000000000000000000000001" {
		t.Fatal("all three")
	}
	if (WorkerRequest{ID: "short", SSH: true}).Valid() || (WorkerRequest{ID: "00000000000000000000000000000001"}).Valid() {
		t.Fatal("valid")
	}
}

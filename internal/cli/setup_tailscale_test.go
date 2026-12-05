package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gm2211/grove/internal/install"
)

const tsApp = "/Applications/Tailscale.app/Contents/MacOS/Tailscale"

// tsFake plays a Tailscale that moves through states: each `status --json` returns the next
// scripted state (the last one repeats). `tailscale up` blocks until its context ends unless upErr
// is set.
type tsFake struct {
	mu       sync.Mutex
	states   []string // BackendState per status read; "ERR" = daemon not answering
	authURL  string   // reported while NeedsLogin, once `up` ran
	upRan    bool
	upErr    error
	upStderr string
	calls    []string
	attached []string
}

func (f *tsFake) Run(ctx context.Context, name string, args ...string) (string, string, error) {
	f.mu.Lock()
	line := strings.TrimSpace(name + " " + strings.Join(args, " "))
	f.calls = append(f.calls, line)
	if len(args) == 2 && args[0] == "status" {
		st := f.states[0]
		if len(f.states) > 1 {
			f.states = f.states[1:]
		}
		url := ""
		if st == "NeedsLogin" && f.upRan {
			url = f.authURL
		}
		f.mu.Unlock()
		if st == "ERR" {
			return "", "failed to connect to local Tailscale daemon", errors.New("exit 1")
		}
		return fmt.Sprintf(`{"BackendState":%q,"AuthURL":%q,"Self":{"TailscaleIPs":["100.64.0.9"]}}`, st, url), "", nil
	}
	if len(args) == 1 && args[0] == "up" {
		f.upRan = true
		err, stderr := f.upErr, f.upStderr
		f.mu.Unlock()
		if err != nil {
			return "", stderr, err
		}
		<-ctx.Done()
		return "", "", ctx.Err()
	}
	f.mu.Unlock()
	return "", "", nil
}
func (f *tsFake) RunWithStdin(ctx context.Context, _ string, name string, args ...string) (string, string, error) {
	return f.Run(ctx, name, args...)
}
func (f *tsFake) RunWithStdinAttached(ctx context.Context, _ string, name string, args ...string) (string, string, error) {
	return f.Run(ctx, name, args...)
}
func (f *tsFake) RunAttached(_ context.Context, name string, args ...string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.attached = append(f.attached, strings.TrimSpace(name+" "+strings.Join(args, " ")))
	return nil
}
func (f *tsFake) RunStreaming(ctx context.Context, _ string, name string, args ...string) error {
	_, _, err := f.Run(ctx, name, args...)
	return err
}

var _ install.Runner = (*tsFake)(nil)

func (f *tsFake) ran(line string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range append(append([]string(nil), f.calls...), f.attached...) {
		if c == line {
			return true
		}
	}
	return false
}

func testTailscaleSetup(f *tsFake, out *bytes.Buffer, installed *bool, brew string) tailscaleSetup {
	return tailscaleSetup{
		r: f, out: out,
		find: func() (string, error) {
			if *installed || len(f.attached) > 0 {
				return tsApp, nil
			}
			return "", errors.New("tailscale not found")
		},
		brew: func() string { return brew },
		poll: time.Millisecond, daemonWait: time.Second, loginWait: time.Second,
	}
}

// A fresh Mac with no Tailscale: setup installs the standalone app, starts it, shows and opens the
// sign-in link, and carries on once the backend runs — no second `grove setup`.
func TestEnsureTailscaleInstallsStartsAndSignsIn(t *testing.T) {
	f := &tsFake{states: []string{"ERR", "ERR", "NoState", "NeedsLogin", "NeedsLogin", "NeedsLogin", "Running"}, authURL: "https://login.tailscale.com/a/abc123"}
	var out bytes.Buffer
	installed := false
	st, err := ensureTailscale(context.Background(), testTailscaleSetup(f, &out, &installed, "/opt/homebrew/bin/brew"))
	if err != nil {
		t.Fatalf("ensureTailscale: %v\n%s", err, out.String())
	}
	if st.BackendState != "Running" || st.TailnetIP() != "100.64.0.9" {
		t.Fatalf("status = %+v", st)
	}
	for _, want := range []string{
		"/opt/homebrew/bin/brew install --cask tailscale-app",
		"/usr/bin/open -g /Applications/Tailscale.app",
		tsApp + " up",
		"/usr/bin/open https://login.tailscale.com/a/abc123",
	} {
		if !f.ran(want) {
			t.Errorf("never ran %q; calls %v attached %v", want, f.calls, f.attached)
		}
	}
	if !strings.Contains(out.String(), "https://login.tailscale.com/a/abc123") {
		t.Errorf("sign-in link not printed:\n%s", out.String())
	}
}

func TestEnsureTailscaleAlreadyRunningTouchesNothing(t *testing.T) {
	f := &tsFake{states: []string{"Running"}}
	var out bytes.Buffer
	installed := true
	if _, err := ensureTailscale(context.Background(), testTailscaleSetup(f, &out, &installed, "brew")); err != nil {
		t.Fatal(err)
	}
	if len(f.calls) != 1 || len(f.attached) != 0 {
		t.Fatalf("calls = %v, attached = %v; want only one status read", f.calls, f.attached)
	}
}

// Logged in before but disconnected: `tailscale up` reconnects with no link to show.
func TestEnsureTailscaleStoppedReconnects(t *testing.T) {
	f := &tsFake{states: []string{"Stopped", "Stopped", "Running"}}
	var out bytes.Buffer
	installed := true
	if _, err := ensureTailscale(context.Background(), testTailscaleSetup(f, &out, &installed, "")); err != nil {
		t.Fatal(err)
	}
	if !f.ran(tsApp + " up") {
		t.Fatalf("tailscale up never ran: %v", f.calls)
	}
	if f.ran("/usr/bin/open -g /Applications/Tailscale.app") {
		t.Fatal("opened the app although its daemon answered")
	}
}

func TestEnsureTailscaleUpFailureSaysWhy(t *testing.T) {
	f := &tsFake{states: []string{"Stopped"}, upErr: errors.New("exit 1"), upStderr: "Error: changing settings via 'tailscale up' requires mentioning all non-default flags"}
	var out bytes.Buffer
	installed := true
	_, err := ensureTailscale(context.Background(), testTailscaleSetup(f, &out, &installed, ""))
	if err == nil || !strings.Contains(err.Error(), "non-default flags") {
		t.Fatalf("err = %v", err)
	}
}

func TestEnsureTailscaleSignInTimesOut(t *testing.T) {
	f := &tsFake{states: []string{"NeedsLogin"}, authURL: "https://login.tailscale.com/a/x"}
	var out bytes.Buffer
	installed := true
	ts := testTailscaleSetup(f, &out, &installed, "")
	ts.loginWait = 50 * time.Millisecond
	if _, err := ensureTailscale(context.Background(), ts); err == nil || !strings.Contains(err.Error(), "not signed in") {
		t.Fatalf("err = %v", err)
	}
}

func TestEnsureTailscaleNoBrewNoTailscale(t *testing.T) {
	f := &tsFake{states: []string{"Running"}}
	var out bytes.Buffer
	installed := false
	_, err := ensureTailscale(context.Background(), testTailscaleSetup(f, &out, &installed, ""))
	if err == nil || !strings.Contains(err.Error(), "tailscale.com/download") {
		t.Fatalf("err = %v", err)
	}
}

// The App Store build can't run headless; setup must not paper over it.
func TestEnsureTailscaleAppStoreRefused(t *testing.T) {
	f := &tsFake{states: []string{"Running"}}
	ts := testTailscaleSetup(f, &bytes.Buffer{}, new(bool), "brew")
	ts.find = func() (string, error) { return "", install.ErrAppStoreTailscale }
	if _, err := ensureTailscale(context.Background(), ts); !errors.Is(err, install.ErrAppStoreTailscale) {
		t.Fatalf("err = %v", err)
	}
	if len(f.attached) != 0 {
		t.Fatalf("installed something: %v", f.attached)
	}
}

// Homebrew's tailscaled is a root daemon grove doesn't install: say how to start it.
func TestEnsureTailscaleFormulaDaemonDown(t *testing.T) {
	f := &tsFake{states: []string{"ERR"}}
	ts := testTailscaleSetup(f, &bytes.Buffer{}, new(bool), "")
	ts.find = func() (string, error) { return "/opt/homebrew/bin/tailscale", nil }
	_, err := ensureTailscale(context.Background(), ts)
	if err == nil || !strings.Contains(err.Error(), "/opt/homebrew/bin/tailscaled install-system-daemon") {
		t.Fatalf("err = %v", err)
	}
}

// A tailnet with device approval: setup says so and keeps waiting instead of failing.
func TestEnsureTailscaleWaitsForDeviceApproval(t *testing.T) {
	f := &tsFake{states: []string{"NeedsLogin", "NeedsMachineAuth", "NeedsMachineAuth", "Running"}}
	var out bytes.Buffer
	installed := true
	if _, err := ensureTailscale(context.Background(), testTailscaleSetup(f, &out, &installed, "")); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "admin/machines") {
		t.Fatalf("no approval hint:\n%s", out.String())
	}
}

package install

import (
	"context"
	"errors"
	"runtime"
	"strings"
	"testing"
)

func TestTailscaleSSHResult(t *testing.T) {
	never := func() (string, error) { t.Fatal("the app build's settings were read"); return "", nil }
	for _, tc := range []struct {
		name, bin, prefs string
		err              error
		warn             bool
		want             string
	}{
		{"app build", tailscaleStandaloneBinary, "", nil, true, "brew install tailscale"},
		{"homebrew off", "/opt/homebrew/bin/tailscale", `{"RunSSH": false}`, nil, true, tailscaleSSHFix},
		{"homebrew on", "/opt/homebrew/bin/tailscale", `{"RunSSH": true, "WantRunning": true}`, nil, false, "on:"},
		{"unreadable", "/opt/homebrew/bin/tailscale", "", errors.New("boom"), true, tailscaleSSHFix},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prefs := func() (string, error) { return tc.prefs, tc.err }
			if tc.bin == tailscaleStandaloneBinary {
				prefs = never
			}
			res := tailscaleSSHResult(tc.bin, prefs)
			if !res.OK {
				t.Fatalf("the check must never fail the doctor: %+v", res)
			}
			if res.Warn != tc.warn || !strings.Contains(res.Detail, tc.want) {
				t.Fatalf("got %+v, want warn=%v and %q in the detail", res, tc.warn, tc.want)
			}
		})
	}
}

func withTailscaledSocket(t *testing.T, path string) {
	t.Helper()
	old := tailscaledSocket
	tailscaledSocket = path
	t.Cleanup(func() { tailscaledSocket = old })
}

func tsOpts(present ...string) Options {
	set := map[string]bool{}
	for _, p := range present {
		set[p] = true
	}
	return Options{GOOS: "darwin",
		Exists:   func(p string) bool { return set[p] },
		LookPath: func(string) (string, error) { return "", errors.New("not found") }}
}

const tsPrefsURL = "http://local-tailscaled.sock/localapi/v0/prefs"

func TestTailscaleSSHStep_Socket(t *testing.T) {
	withTailscaledSocket(t, "/var/run/tailscaled.socket")
	r := NewFakeRunner()
	step := tailscaleSSHStep(r, tsOpts("/var/run/tailscaled.socket"))
	if step == nil || !step.Privileged || step.SkipReason != "" || step.Name != "tailscale-ssh" {
		t.Fatalf("got %+v", step)
	}
	root, err := step.Root(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := "/usr/bin/curl -fsS -m 10 --unix-socket '/var/run/tailscaled.socket' -X PATCH -H 'Content-Type: application/json' --data '{\"RunSSHSet\":true,\"RunSSH\":true}' " + tsPrefsURL + " >/dev/null\n"
	if shQuote("/var/run/tailscaled.socket") == "/var/run/tailscaled.socket" {
		want = strings.Replace(want, "'/var/run/tailscaled.socket'", "/var/run/tailscaled.socket", 1)
	}
	if root != want {
		t.Fatalf("root text:\n%q\nwant\n%q", root, want)
	}
	if strings.Contains(root, "sudo") {
		t.Fatal("a Root text has no sudo")
	}
}

func TestTailscaleSSHStep_Check(t *testing.T) {
	withTailscaledSocket(t, "/var/run/tailscaled.socket")
	get := "/usr/bin/curl -sS -m 5 --unix-socket /var/run/tailscaled.socket " + tsPrefsURL
	for _, tc := range []struct {
		name string
		res  FakeResult
		want bool
	}{
		{"on", FakeResult{Stdout: `{"RunSSH": true}`}, true},
		{"off", FakeResult{Stdout: `{"RunSSH": false}`}, false},
		{"unreadable", FakeResult{Err: errors.New("boom")}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := NewFakeRunner()
			r.Script(get, tc.res)
			step := tailscaleSSHStep(r, tsOpts("/var/run/tailscaled.socket"))
			ok, err := step.Check(context.Background())
			if err != nil || ok != tc.want {
				t.Fatalf("got %v, %v", ok, err)
			}
		})
	}
}

func TestTailscaleSSHStep_Apply(t *testing.T) {
	withTailscaledSocket(t, "/var/run/tailscaled.socket")
	r := NewFakeRunner()
	step := tailscaleSSHStep(r, tsOpts("/var/run/tailscaled.socket"))
	if err := step.Apply(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(r.Calls) != 1 || r.Calls[0].Name != "/usr/bin/curl" || !strings.Contains(strings.Join(r.Calls[0].Args, " "), `PATCH`) {
		t.Fatalf("calls: %+v", r.Calls)
	}
}

func TestTailscaleSSHStep_AppAndNone(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("FindTailscale looks for Tailscale's macOS app only on darwin")
	}
	withTailscaledSocket(t, "/nonexistent/tailscaled.socket")
	step := tailscaleSSHStep(NewFakeRunner(), tsOpts(tailscaleStandaloneBinary))
	if step == nil || step.Privileged || !strings.Contains(step.SkipReason, "brew install tailscale") {
		t.Fatalf("app build: %+v", step)
	}
	if step := tailscaleSSHStep(NewFakeRunner(), tsOpts()); step != nil {
		t.Fatalf("no tailscale: %+v", step)
	}
	o := tsOpts()
	o.GOOS = "linux"
	if step := tailscaleSSHStep(NewFakeRunner(), o); step != nil {
		t.Fatalf("linux: %+v", step)
	}
}

func TestTailscaleSSHStep_RootlessSkips(t *testing.T) {
	withTailscaledSocket(t, "/var/run/tailscaled.socket")
	o := tsOpts("/var/run/tailscaled.socket")
	o.Rootless = true
	var got *Step
	for _, s := range rootlessSkipSteps(o) {
		if s.Name == "tailscale-ssh" {
			s := s
			got = &s
		}
	}
	if got == nil || got.Privileged || !strings.Contains(got.SkipReason, "sudo tailscale set --ssh") {
		t.Fatalf("rootless: %+v", got)
	}
}

func TestCheckTailscaleSSH_PrefersSocket(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("FindTailscale looks for Tailscale's macOS app only on darwin")
	}
	withTailscaledSocket(t, "/var/run/tailscaled.socket")
	r := NewFakeRunner()
	r.Script("/usr/bin/curl -sS -m 5 --unix-socket /var/run/tailscaled.socket "+tsPrefsURL, FakeResult{Stdout: `{"RunSSH": true}`})
	o := tsOpts("/var/run/tailscaled.socket", "/opt/homebrew/bin/tailscale")
	res := checkTailscaleSSH(context.Background(), r, o)
	if res.Warn || !strings.HasPrefix(res.Detail, "on:") {
		t.Fatalf("got %+v", res)
	}
	for _, c := range r.Calls {
		if strings.Contains(c.Name, "tailscale") {
			t.Fatalf("the CLI was asked: %+v", c)
		}
	}
}

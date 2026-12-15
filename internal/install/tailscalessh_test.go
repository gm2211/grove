package install

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestTailscaleSSHResult(t *testing.T) {
	never := func() (string, error) { t.Fatal("the app build's settings were read"); return "", nil }
	for _, tc := range []struct {
		name, bin, prefs string
		err              error
		rootless         bool
		ok, warn, person bool
		want, fix        string
	}{
		{"app build fails, and a person fixes it", tailscaleStandaloneBinary, "", nil, false, false, false, true, "macOS app", tailscaleSSHAppFix},
		{"homebrew off fails, fixable by doctor --fix", "/opt/homebrew/bin/tailscale", `{"RunSSH": false}`, nil, false, false, false, false, "Tailscale SSH is off", "sudo grove doctor --fix"},
		{"rootless off needs an admin", "/opt/homebrew/bin/tailscale", `{"RunSSH": false}`, nil, true, false, false, true, "Tailscale SSH is off", tailscaleSSHFix},
		{"homebrew on", "/opt/homebrew/bin/tailscale", `{"RunSSH": true, "WantRunning": true}`, nil, false, true, false, false, "on:", ""},
		{"unreadable stays a warning", "/opt/homebrew/bin/tailscale", "", errors.New("boom"), false, true, true, false, "cannot read", tailscaleSSHFix},
		{"garbage stays a warning", "/opt/homebrew/bin/tailscale", "not json", nil, false, true, true, false, "cannot read", tailscaleSSHFix},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prefs := func() (string, error) { return tc.prefs, tc.err }
			if tc.bin == tailscaleStandaloneBinary {
				prefs = never
			}
			res := tailscaleSSHResult(Options{Rootless: tc.rootless}, tc.bin, prefs)
			if res.OK != tc.ok || res.Warn != tc.warn || res.Person != tc.person || res.Remediation != tc.fix || !strings.Contains(res.Detail, tc.want) {
				t.Fatalf("got %+v, want ok=%v warn=%v person=%v fix=%q detail~%q", res, tc.ok, tc.warn, tc.person, tc.fix, tc.want)
			}
			if tc.warn && tc.fix != "" && !strings.Contains(res.Detail, tc.fix) {
				t.Fatalf("a warning carries its action in the detail: %+v", res)
			}
		})
	}
}

// checkTailscaleSSH with an injected CLI path: the app build fails and no Tailscale CLI warns,
// whatever the OS the test runs on.
func TestCheckTailscaleSSH_AppBuildFailsAndNoCLIWarns(t *testing.T) {
	withTailscaledSocket(t, "/nonexistent/tailscaled.socket")
	o := Options{GOOS: "darwin", Exists: func(string) bool { return false },
		LookPath: func(string) (string, error) { return tailscaleStandaloneBinary, nil }}
	res := checkTailscaleSSH(context.Background(), NewFakeRunner(), o)
	if res.OK || !res.Person || res.Remediation != tailscaleSSHAppFix {
		t.Fatalf("app build: %+v", res)
	}
	o.LookPath = func(string) (string, error) { return "", errors.New("not found") }
	res = checkTailscaleSSH(context.Background(), NewFakeRunner(), o)
	if !res.OK || !res.Warn || !strings.Contains(res.Detail, "no Tailscale CLI") {
		t.Fatalf("no CLI: %+v", res)
	}
}

func TestCheckTailscaleSSH_OffFailsWithTheDoctorFix(t *testing.T) {
	withTailscaledSocket(t, "/var/run/tailscaled.socket")
	r := NewFakeRunner()
	r.Script("/usr/bin/curl -sS -m 5 --unix-socket /var/run/tailscaled.socket "+tsPrefsURL, FakeResult{Stdout: `{"RunSSH": false}`})
	o := Options{GOOS: "darwin",
		Exists:   func(p string) bool { return p == "/var/run/tailscaled.socket" },
		LookPath: func(string) (string, error) { return "/opt/homebrew/bin/tailscale", nil }}
	res := checkTailscaleSSH(context.Background(), r, o)
	if res.OK || res.Person || res.Remediation != "sudo grove doctor --fix" {
		t.Fatalf("off: %+v", res)
	}
}

// Only a Mac with a worker gets the row: a client-only Mac or a Linux box has none.
func TestRunDoctor_TailscaleSSHRowOnlyForWorkerMacs(t *testing.T) {
	has := func(rs []CheckResult) bool {
		for _, r := range rs {
			if r.Name == "tailscale-ssh" {
				return true
			}
		}
		return false
	}
	home := t.TempDir()
	o := Options{GOOS: "darwin", Home: home, LaunchDaemons: t.TempDir(), User: "argos", Exists: func(string) bool { return false },
		LookPath: func(string) (string, error) { return "/opt/homebrew/bin/tailscale", nil }}
	if has(RunDoctor(context.Background(), NewFakeRunner(), o, nil)) {
		t.Fatal("a Mac with no worker got the row")
	}
	wrapper := workerWrapperPath(o)
	if err := os.MkdirAll(filepath.Dir(wrapper), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(wrapper, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if !has(RunDoctor(context.Background(), NewFakeRunner(), o, nil)) {
		t.Fatal("a worker Mac got no row")
	}
	o.GOOS = "linux"
	if has(RunDoctor(context.Background(), NewFakeRunner(), o, nil)) {
		t.Fatal("a Linux box got the row")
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

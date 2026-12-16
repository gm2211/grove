package cli

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/gm2211/grove/internal/install"
	"github.com/gm2211/grove/internal/registryauth"
)

type fakeRegistryAPI struct {
	status  *registryauth.Status
	enabled []registryauth.EnableRequest
	scoped  []registryauth.ScopeRequest
}

func (f *fakeRegistryAPI) RegistryPull(context.Context) (*registryauth.Status, error) {
	if f.status == nil {
		return &registryauth.Status{}, nil
	}
	return f.status, nil
}
func (f *fakeRegistryAPI) EnableRegistryPull(_ context.Context, r registryauth.EnableRequest) (*registryauth.Status, error) {
	f.enabled = append(f.enabled, r)
	return &registryauth.Status{Enabled: true}, nil
}
func (f *fakeRegistryAPI) UpdateRegistryPullScope(_ context.Context, r registryauth.ScopeRequest) (*registryauth.Status, error) {
	f.scoped = append(f.scoped, r)
	return &registryauth.Status{Enabled: true}, nil
}

// stubDoctor replaces every seam the doctor flow touches; checks answers each run in turn (the
// last one repeats).
func stubDoctor(t *testing.T, terminal bool, checks ...[]install.CheckResult) (fixes *int) {
	t.Helper()
	n := 0
	fixes = new(int)
	oldChecks, oldFix, oldTerm, oldEUID := doctorChecks, doctorFix, stdinIsTerminal, doctorEUID
	doctorEUID = func() int { return 501 }
	// Arming a registry login restarts this Mac's Orchard worker: never the developer's real one.
	oldRunner := doctorRunner
	doctorRunner = install.NewFakeRunner()
	oldRun, oldAPI, oldLocal, oldOpen, oldWait := doctorRunGrove, doctorRegistryAPI, doctorRegistryLocalLogin, doctorOpenURL, doctorWorkerPickupWait
	doctorChecks = func(context.Context) ([]install.CheckResult, error) {
		r := checks[min(n, len(checks)-1)]
		n++
		return r, nil
	}
	doctorFix = func(context.Context, io.Reader, io.Writer) error { *fixes++; return nil }
	stdinIsTerminal = func() bool { return terminal }
	doctorRunGrove = func(context.Context, ...string) error { return nil }
	doctorRegistryAPI = func() (registryPullAPI, error) { return nil, errors.New("not an operator") }
	doctorRegistryLocalLogin = func(context.Context, string, string) error { return errors.New("unexpected local login") }
	doctorOpenURL = func(context.Context, string) {}
	doctorWorkerPickupWait = 0
	t.Cleanup(func() {
		doctorRunner = oldRunner
		doctorChecks, doctorFix, stdinIsTerminal, doctorEUID = oldChecks, oldFix, oldTerm, oldEUID
		doctorRunGrove, doctorRegistryAPI, doctorRegistryLocalLogin, doctorOpenURL, doctorWorkerPickupWait = oldRun, oldAPI, oldLocal, oldOpen, oldWait
	})
	return fixes
}

func runDoctorWith(t *testing.T, input string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	doctorCmd.SetIn(strings.NewReader(input))
	doctorCmd.SetOut(&out)
	t.Cleanup(func() { doctorCmd.SetIn(nil); doctorCmd.SetOut(nil) })
	err := runDoctor(doctorCmd, nil)
	return out.String(), err
}

var (
	okRow       = install.CheckResult{Name: "tart", OK: true, Detail: "installed"}
	registryRow = install.CheckResult{Name: "registry-login", Person: true, Items: []string{"ghcr.io/gm2211/grove-macos-worker:latest"},
		Detail: "ghcr.io won't let this Mac pull ghcr.io/gm2211/grove-macos-worker:latest without a login", Remediation: "make it public"}
	registryFixed = install.CheckResult{Name: "registry-login", OK: true, Detail: "no login needed: public"}
)

// The loop Giulio hit: the only failure is one --fix can't repair, yet doctor offered "Fix it?",
// re-ran the install, changed nothing and failed again. Now it never offers the install for it.
func TestDoctor_PersonOnlyFailureNeverRunsTheInstall(t *testing.T) {
	fixes := stubDoctor(t, true, []install.CheckResult{okRow, registryRow})
	out, err := runDoctorWith(t, "s\n")
	if *fixes != 0 {
		t.Errorf("ran the automatic fix %d times for a failure it can't fix", *fixes)
	}
	if strings.Contains(out, "Fix it?") || strings.Contains(out, "Fix now?") {
		t.Errorf("offered an automatic fix:\n%s", out)
	}
	if !strings.Contains(out, "[1/1] registry-login") || !strings.Contains(out, "Make the package public") {
		t.Errorf("no walkthrough:\n%s", out)
	}
	if err == nil {
		t.Error("a skipped step must still fail the doctor")
	}
}

func TestDoctor_RegistryWalkthroughMakePublicThenRecheck(t *testing.T) {
	opened := 0
	stubDoctor(t, true, []install.CheckResult{okRow, registryRow}, []install.CheckResult{okRow, registryFixed})
	doctorOpenURL = func(_ context.Context, u string) {
		opened++
		if u != "https://github.com/users/gm2211/packages/container/grove-macos-worker/settings" {
			t.Errorf("opened %s", u)
		}
	}
	out, err := runDoctorWith(t, "1\n\n")
	if err != nil || opened != 1 || !strings.Contains(out, "✓ All fixed") {
		t.Errorf("err=%v opened=%d\n%s", err, opened, out)
	}
}

// A typed token goes to the control plane (never argv, never echoed), scoped to the images.
func TestDoctor_RegistryWalkthroughArmsATypedTokenOnTheControlPlane(t *testing.T) {
	api := &fakeRegistryAPI{}
	stubDoctor(t, true, []install.CheckResult{okRow, registryRow}, []install.CheckResult{okRow, registryFixed})
	doctorRegistryAPI = func() (registryPullAPI, error) { return api, nil }
	out, err := runDoctorWith(t, "2\n\nghp_secret123\n")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if len(api.enabled) != 1 {
		t.Fatalf("enable calls: %+v", api.enabled)
	}
	got := api.enabled[0]
	if got.User != "gm2211" || got.Token != "ghp_secret123" || len(got.Repos) != 1 || got.Repos[0] != "gm2211/grove-macos-worker" {
		t.Errorf("enable request %+v", got)
	}
	if strings.Contains(out, "ghp_secret123") {
		t.Error("the token was printed")
	}
}

// With a login already armed on the control plane, option 2 widens its scope: no token at all.
func TestDoctor_RegistryWalkthroughWidensAnArmedLogin(t *testing.T) {
	api := &fakeRegistryAPI{status: &registryauth.Status{Enabled: true, Registry: "ghcr.io", User: "gm2211", Repos: []string{"gm2211/argos-ci"}}}
	stubDoctor(t, true, []install.CheckResult{okRow, registryRow}, []install.CheckResult{okRow, registryFixed})
	doctorRegistryAPI = func() (registryPullAPI, error) { return api, nil }
	out, err := runDoctorWith(t, "2\n")
	if err != nil || len(api.scoped) != 1 || api.scoped[0].Add[0] != "gm2211/grove-macos-worker" || len(api.enabled) != 0 {
		t.Errorf("err=%v scoped=%+v enabled=%+v\n%s", err, api.scoped, api.enabled, out)
	}
}

// Fixable failures still get the automatic fix, and person-only ones are walked through after it.
func TestDoctor_AutoFixFirstThenWalkthrough(t *testing.T) {
	broken := install.CheckResult{Name: "broker", Detail: "not loaded", Remediation: "grove doctor --fix"}
	tailscale := install.CheckResult{Name: "tailscale", Person: true, Detail: "not connected", Remediation: "run `tailscale up`"}
	fixes := stubDoctor(t, true,
		[]install.CheckResult{broken, tailscale},
		[]install.CheckResult{tailscale},
		[]install.CheckResult{{Name: "tailscale", OK: true}})
	out, err := runDoctorWith(t, "\n\n")
	if *fixes != 1 || err != nil {
		t.Errorf("fixes=%d err=%v\n%s", *fixes, err, out)
	}
	if !strings.Contains(out, "grove can fix broker by itself") || !strings.Contains(out, "To do:   run `tailscale up`") {
		t.Errorf("output:\n%s", out)
	}
}

// A step with a grove command offers to run it.
func TestDoctor_WalkthroughRunsTheOfferedCommand(t *testing.T) {
	tls := install.CheckResult{Name: "nomad-tls", Person: true, Detail: "no CA", Run: []string{"install", "--role", "control-plane"}}
	stubDoctor(t, true, []install.CheckResult{tls}, []install.CheckResult{{Name: "nomad-tls", OK: true}})
	var ran []string
	doctorRunGrove = func(_ context.Context, args ...string) error { ran = args; return nil }
	out, err := runDoctorWith(t, "\n")
	if err != nil || strings.Join(ran, " ") != "install --role control-plane" {
		t.Errorf("err=%v ran=%v\n%s", err, ran, out)
	}
}

// No terminal: nothing is asked; the output says which failures --fix repairs and which need a person.
func TestDoctor_NoTerminalSaysWhichNeedAPerson(t *testing.T) {
	fixes := stubDoctor(t, false, []install.CheckResult{registryRow})
	out, err := runDoctorWith(t, "")
	if err == nil || *fixes != 0 || !strings.Contains(out, "Registry-login needs you") || !strings.Contains(out, "-> make it public") {
		t.Errorf("err=%v fixes=%d\n%s", err, *fixes, out)
	}
}

func TestReadLineKeepsTheRestForTheNextPrompt(t *testing.T) {
	in := bufio.NewReader(strings.NewReader("a\nb\n"))
	if readLine(in) != "a" || readLine(in) != "b" {
		t.Error("lines lost between prompts")
	}
	raw := strings.NewReader("x\ny\n")
	if readLine(raw) != "x" || readLine(raw) != "y" {
		t.Error("lines lost from an unbuffered reader")
	}
}

// stdin at EOF (ssh host 'grove doctor </dev/null') with the terminal check fooled: the automatic
// fix is never taken as the default.
func TestDoctor_EOFStdinNeverRunsTheAutoFix(t *testing.T) {
	broken := install.CheckResult{Name: "broker", Detail: "not loaded", Remediation: "grove doctor --fix"}
	fixes := stubDoctor(t, true, []install.CheckResult{broken})
	out, err := runDoctorWith(t, "")
	if *fixes != 0 || err == nil {
		t.Errorf("fixes=%d err=%v\n%s", *fixes, err, out)
	}
}

func TestDoctor_NoTerminalNeverPromptsOrFixes(t *testing.T) {
	broken := install.CheckResult{Name: "broker", Detail: "not loaded", Remediation: "grove doctor --fix"}
	fixes := stubDoctor(t, false, []install.CheckResult{broken})
	out, err := runDoctorWith(t, "y\ny\n")
	if *fixes != 0 || err == nil || strings.Contains(out, "Fix now?") {
		t.Errorf("fixes=%d err=%v\n%s", *fixes, err, out)
	}
}

// The walkthrough on a closed stdin asks once, says why it stopped, and returns.
func TestDoctor_WalkthroughEOFAsksOnceAndReturns(t *testing.T) {
	stubDoctor(t, true, []install.CheckResult{okRow, registryRow})
	out, err := runDoctorWith(t, "")
	if err == nil {
		t.Error("must still fail")
	}
	if n := strings.Count(out, "How should this Mac get"); n != 1 {
		t.Errorf("asked %d times:\n%s", n, out)
	}
	if !strings.Contains(out, "No answer (stdin closed)") || strings.Contains(out, "Moving on") {
		t.Errorf("output:\n%s", out)
	}
}

func TestDoctor_WalkthroughGenericEOFAsksOnce(t *testing.T) {
	tailscale := install.CheckResult{Name: "tailscale", Person: true, Detail: "not connected", Remediation: "run `tailscale up`"}
	stubDoctor(t, true, []install.CheckResult{tailscale})
	out, err := runDoctorWith(t, "")
	if err == nil || strings.Count(out, "When it's done:") != 1 || !strings.Contains(out, "No answer (stdin closed)") {
		t.Errorf("err=%v\n%s", err, out)
	}
}

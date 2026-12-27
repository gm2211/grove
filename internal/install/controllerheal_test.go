package install

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gm2211/grove/internal/config"
)

func controllerHealFixture(t *testing.T) (Options, string, string, *FakeRunner) {
	t.Helper()
	controllerHealPoll, controllerHealDeadline, controllerHealSettle = time.Millisecond, 5*time.Millisecond, time.Millisecond
	t.Cleanup(func() {
		controllerHealPoll, controllerHealDeadline, controllerHealSettle = 5*time.Second, 2*time.Minute, time.Second
	})
	opts, cfg, r := controllerDoctorFixture(t, "darwin")
	cfgDir := filepath.Join(opts.Home, ".config", "grove")
	if err := config.Save(filepath.Join(cfgDir, "config.yaml"), cfg); err != nil {
		t.Fatal(err)
	}
	// The plist an older grove rendered: a bare `controller run`.
	plist := filepath.Join(opts.LaunchAgentsDir(), orchardControllerLabel+".plist")
	old, err := renderControllerPlist(opts, cfgDir, "/Users/argos/.local/bin/orchard", []string{"controller", "run"}, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(plist, []byte(old), 0o644); err != nil {
		t.Fatal(err)
	}
	r.Script(fmt.Sprintf("launchctl print gui/%d/com.grove.orchard-controller", os.Getuid()), FakeResult{Stdout: driftLaunchctlPrint})
	return opts, cfgDir, plist, r
}

// The Studio's case: a stale plist on disk, and a running controller with an extra flag and a
// bootstrap admin token. The plist is rewritten to the rendered one and the job reloaded onto it.
func TestHealOrchardController_ReloadsADriftedController(t *testing.T) {
	opts, cfgDir, plist, r := controllerHealFixture(t)
	heal, err := HealOrchardController(context.Background(), r, opts, cfgDir, func(context.Context) error { return nil })
	if err != nil {
		t.Fatalf("heal: %v", err)
	}
	if !heal.Rewrote || !heal.Restarted || heal.RolledBack {
		t.Fatalf("heal = %+v", heal)
	}
	got, _ := os.ReadFile(plist)
	program, args, _ := expectedControllerUnit(context.Background(), r, opts, &config.Config{Orchard: config.Endpoint{URL: "http://100.101.229.60:6120"}})
	want, _ := renderControllerPlist(opts, cfgDir, program, args, false)
	if string(got) != want {
		t.Fatalf("plist =\n%s\nwant the rendered one:\n%s", got, want)
	}
	if !strings.Contains(string(got), "<string>--listen</string>") || strings.Contains(string(got), "BOOTSTRAP") {
		t.Fatalf("rendered plist lacks --listen or carries the bootstrap token:\n%s", got)
	}
	domain := fmt.Sprintf("gui/%d", os.Getuid())
	if !r.CalledWith("launchctl bootout "+domain+"/"+orchardControllerLabel) || !r.CalledWith("launchctl bootstrap "+domain+" "+plist) {
		t.Fatalf("controller not reloaded: %+v", r.Calls)
	}
	if strings.Contains(fmt.Sprintf("%+v", heal), "s3cret-value") {
		t.Fatalf("a token value reached the result: %+v", heal)
	}
}

// A reloaded controller that never answers is put back on what was running, without the token.
func TestHealOrchardController_RollsBackWhenTheControllerNeverAnswers(t *testing.T) {
	opts, cfgDir, plist, r := controllerHealFixture(t)
	heal, err := HealOrchardController(context.Background(), r, opts, cfgDir, func(context.Context) error { return errors.New("connection refused") })
	if err == nil || !heal.RolledBack {
		t.Fatalf("heal = %+v, err = %v; want a rollback", heal, err)
	}
	got, _ := os.ReadFile(plist)
	for _, want := range []string{"/Users/argos/.local/bin/orchard", "<string>--insecure-allow-host-dirs</string>", "<string>100.101.229.60:6120</string>"} {
		if !strings.Contains(string(got), want) {
			t.Fatalf("rolled-back plist lacks %s:\n%s", want, got)
		}
	}
	if strings.Contains(string(got), "BOOTSTRAP") || strings.Contains(string(got), "s3cret") {
		t.Fatalf("the rollback brought the bootstrap token back:\n%s", got)
	}
	n := 0
	for _, c := range r.Calls {
		if c.Name == "launchctl" && len(c.Args) > 0 && c.Args[0] == "bootstrap" {
			n++
		}
	}
	if n != 2 {
		t.Fatalf("bootstrap ran %d times, want 2 (reload, rollback)", n)
	}
}

// A controller that runs the rendered unit, from the rendered plist, is left alone.
func TestHealOrchardController_LeavesAMatchingControllerAlone(t *testing.T) {
	opts, cfgDir, plist, r := controllerHealFixture(t)
	program, args, _ := expectedControllerUnit(context.Background(), r, opts, &config.Config{Orchard: config.Endpoint{URL: "http://100.101.229.60:6120"}})
	want, _ := renderControllerPlist(opts, cfgDir, program, args, false)
	if err := os.WriteFile(plist, []byte(want), 0o644); err != nil {
		t.Fatal(err)
	}
	r.Script(fmt.Sprintf("launchctl print gui/%d/com.grove.orchard-controller", os.Getuid()), FakeResult{Stdout: "\targuments = {\n\t\t" + program +
		"\n\t\t" + strings.Join(args, "\n\t\t") + "\n\t}\n\tpid = 7\n"})
	heal, err := HealOrchardController(context.Background(), r, opts, cfgDir, func(context.Context) error { return nil })
	if err != nil || heal.Rewrote || heal.Restarted {
		t.Fatalf("heal = %+v, err = %v; want nothing done", heal, err)
	}
	for _, c := range r.Calls {
		if c.Name == "launchctl" && c.Args[0] != "print" {
			t.Fatalf("ran %s on a matching controller", c.String())
		}
	}
}

// With a private pool in fleet.yaml, the controller is reloaded with the model folder's read-only
// rule, but only onto an Orchard that knows the flag: an older one is replaced first, and never
// started with it.
func TestHealOrchardController_AllowsThePrivatePoolsModelFolder(t *testing.T) {
	const rule = "<string>--host-dir-policies=/Users/Shared/grove-models:ro</string>"
	for name, tc := range map[string]struct {
		help, version    string
		regular          bool
		want, downloaded bool
	}{
		"knows the flag":             {help: "--host-dir-policies strings", version: "0.1.200", regular: true, want: true},
		"older, updated by a worker": {help: "--listen string", version: "0.1.200"},
		"older, its own binary":      {help: "--listen string", version: "0.1.200", regular: true, downloaded: true},
	} {
		t.Run(name, func(t *testing.T) {
			opts, cfgDir, plist, r := controllerHealFixture(t)
			opts.GroveVersion = tc.version
			opts.LookPath = func(string) (string, error) { return "", errors.New("not found") }
			if err := os.WriteFile(filepath.Join(cfgDir, "fleet.yaml"), []byte(privateModelsFleet), 0o644); err != nil {
				t.Fatal(err)
			}
			program := filepath.Join(orchardBinDir(opts), orchardBinName)
			if err := os.MkdirAll(filepath.Dir(program), 0o755); err != nil {
				t.Fatal(err)
			}
			if tc.regular {
				if err := os.WriteFile(program, []byte("orchard"), 0o755); err != nil {
					t.Fatal(err)
				}
			} else if err := os.Symlink("/nowhere/orchard", program); err != nil {
				t.Fatal(err)
			}
			r.Script(program+" controller run --help", FakeResult{Stdout: tc.help})
			_, err := HealOrchardController(context.Background(), r, opts, cfgDir, func(context.Context) error { return nil })
			got, _ := os.ReadFile(plist)
			if strings.Contains(string(got), rule) != tc.want {
				t.Errorf("rule in the plist = %v, want %v (err %v):\n%s", !tc.want, tc.want, err, got)
			}
			fetched := false
			for _, c := range r.Calls {
				fetched = fetched || strings.Contains(c.String(), "/releases/download/v"+tc.version+"/")
			}
			if fetched != tc.downloaded {
				t.Errorf("fetched the release's Orchard = %v, want %v (err %v)", fetched, tc.downloaded, err)
			}
		})
	}
}

// The Studio's case: the control plane's account has no screen session, so launchd runs its agents
// in user/<uid> and answers 125 for gui/<uid>. The drift is still seen, and the reload stays there.
func TestHealOrchardController_ReloadsInTheUserDomain(t *testing.T) {
	opts, cfgDir, plist, r := controllerHealFixture(t)
	inUserDomain(r)
	heal, err := HealOrchardController(context.Background(), r, opts, cfgDir, func(context.Context) error { return nil })
	if err != nil || !heal.Restarted || heal.RolledBack {
		t.Fatalf("heal = %+v, err = %v; want a reload", heal, err)
	}
	domain := fmt.Sprintf("user/%d", os.Getuid())
	if !r.CalledWith("launchctl bootout "+domain+"/"+orchardControllerLabel) || !r.CalledWith("launchctl bootstrap "+domain+" "+plist) {
		t.Fatalf("controller not reloaded in %s: %+v", domain, r.Calls)
	}
	for _, c := range r.Calls {
		if c.Name == "launchctl" && c.Args[0] != "print" && strings.Contains(c.String(), "gui/") {
			t.Fatalf("ran %s for a job in %s", c.String(), domain)
		}
	}
	// Without the session type launchd refuses the plist in that domain.
	if got, _ := os.ReadFile(plist); !strings.Contains(string(got), "<key>LimitLoadToSessionType</key>\n\t<array>\n\t\t<string>Background</string>") {
		t.Fatalf("the reloaded plist can't be loaded in %s:\n%s", domain, got)
	}
	if len(checkOrchardControllerDrift(context.Background(), r, opts, &config.Config{Orchard: config.Endpoint{URL: "http://100.101.229.60:6120"}})) == 0 {
		t.Fatal("grove doctor doesn't see the controller in the user domain")
	}
}

// A plist launchd refuses is swapped for what was running, never left with no controller loaded.
func TestHealOrchardController_PutsBackWhatRanWhenLaunchdRefusesTheNewPlist(t *testing.T) {
	opts, cfgDir, plist, r := controllerHealFixture(t)
	inUserDomain(r)
	program, args, _ := expectedControllerUnit(context.Background(), r, opts, &config.Config{Orchard: config.Endpoint{URL: "http://100.101.229.60:6120"}})
	want, _ := renderControllerPlist(opts, cfgDir, program, args, true)
	refusing := &refusingLaunchd{FakeRunner: r, plist: plist, refuse: want}
	heal, err := HealOrchardController(context.Background(), refusing, opts, cfgDir, func(context.Context) error { return nil })
	if err == nil || !heal.RolledBack || heal.Restarted {
		t.Fatalf("heal = %+v, err = %v; want a rollback", heal, err)
	}
	got, _ := os.ReadFile(plist)
	if refusing.loaded != string(got) || !strings.Contains(refusing.loaded, "<string>Background</string>") || !strings.Contains(refusing.loaded, "<string>--insecure-allow-host-dirs</string>") {
		t.Fatalf("launchd holds\n%s\nwant the arguments that were running", refusing.loaded)
	}
}

// `grove install` and grove serve render the same plist there, so neither undoes the other.
func TestControlPlanePlan_ControllerPlistInTheUserDomain(t *testing.T) {
	opts, cfgDir, plist, r := controllerHealFixture(t)
	inUserDomain(r)
	render := func() string {
		t.Helper()
		for _, s := range controlPlaneServiceSteps(r, opts, cfgDir, "/Users/argos/.local/bin/orchard", true) {
			if s.Name == "launchagent:orchard-controller" {
				if err := s.Apply(context.Background()); err != nil {
					t.Fatal(err)
				}
			}
		}
		got, _ := os.ReadFile(plist)
		return string(got)
	}
	if got := render(); !strings.Contains(got, "<string>Background</string>") {
		t.Fatalf("install rendered a plist launchd can't load in user/<uid>:\n%s", got)
	}
	// Stopped, the plist on disk still says where it belongs.
	r.Script(fmt.Sprintf("launchctl print user/%d/com.grove.orchard-controller", os.Getuid()), FakeResult{Err: errors.New("exit status 113")})
	if got := render(); !strings.Contains(got, "<string>Background</string>") {
		t.Fatalf("install dropped the session type of a stopped controller:\n%s", got)
	}
}

func inUserDomain(r *FakeRunner) {
	r.Script(fmt.Sprintf("launchctl print gui/%d/com.grove.orchard-controller", os.Getuid()),
		FakeResult{Stderr: "Could not print domain: 125: Domain does not support specified action", Err: errors.New("exit status 125")})
	r.Script(fmt.Sprintf("launchctl print user/%d/com.grove.orchard-controller", os.Getuid()), FakeResult{Stdout: driftLaunchctlPrint})
}

// refusingLaunchd refuses to bootstrap one plist text and remembers what it last loaded.
type refusingLaunchd struct {
	*FakeRunner
	plist, refuse, loaded string
}

func (l *refusingLaunchd) Run(ctx context.Context, name string, args ...string) (string, string, error) {
	if name == "launchctl" && args[0] == "bootstrap" {
		text, _ := os.ReadFile(l.plist)
		if string(text) == l.refuse {
			return "", "Bootstrap failed: 5: Input/output error", errors.New("exit status 5")
		}
		l.loaded = string(text)
	}
	return l.FakeRunner.Run(ctx, name, args...)
}

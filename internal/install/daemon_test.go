package install

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

// planWorker builds the worker plan for opts on r.
func planWorker(t *testing.T, r *FakeRunner, opts Options) []Step {
	t.Helper()
	return planWorkerOut(t, r, opts, io.Discard)
}

// planWorkerOut is planWorker with the plan's progress output sent to out.
func planWorkerOut(t *testing.T, r *FakeRunner, opts Options, out io.Writer) []Step {
	t.Helper()
	scriptTailscaleUp(r)
	scriptPinnedDownloads(r, opts)
	steps, err := BuildPlan(r, opts, out)
	if err != nil {
		t.Fatalf("BuildPlan: %v", err)
	}
	return steps
}

func stepNamed(t *testing.T, steps []Step, name string) Step {
	t.Helper()
	for _, s := range steps {
		if s.Name == name {
			return s
		}
	}
	t.Fatalf("no step %q in the plan", name)
	return Step{}
}

func gui(label string) string { return "gui/" + strconv.Itoa(os.Getuid()) + "/" + label }

func TestRenderLaunchAgent_UserName(t *testing.T) {
	got, err := RenderLaunchAgent(LaunchAgentSpec{Label: "com.grove.x", UserName: "argos", Program: "/p", StdoutPath: "/o", StderrPath: "/e"})
	if err != nil {
		t.Fatal(err)
	}
	want := `	<key>UserName</key>
	<string>argos</string>
`
	if !strings.Contains(got, want) {
		t.Errorf("plist lacks UserName:\n%s", got)
	}
	if strings.Index(got, "<key>UserName</key>") < strings.Index(got, "</array>") {
		t.Errorf("UserName should follow ProgramArguments:\n%s", got)
	}
	plain, _ := RenderLaunchAgent(LaunchAgentSpec{Label: "com.grove.x", Program: "/p"})
	if strings.Contains(plain, "UserName") {
		t.Errorf("an agent has no UserName:\n%s", plain)
	}
}

func TestDaemonPlist_NeverRoot(t *testing.T) {
	opts := testWorkerOptions(t.TempDir())
	for _, d := range workerDaemons(opts) {
		plist, err := d.Render()
		if err != nil {
			t.Fatalf("%s: %v", d.Label, err)
		}
		if !strings.Contains(plist, "<key>UserName</key>\n\t<string>worker-user</string>") {
			t.Errorf("%s runs as root: it has no UserName:\n%s", d.Label, plist)
		}
	}
	opts.User = "root"
	for _, d := range workerDaemons(opts) {
		if plist, err := d.Render(); err == nil {
			t.Errorf("%s rendered for root:\n%s", d.Label, plist)
		}
	}
	if _, err := BuildPlan(NewFakeRunner(), opts, io.Discard); err == nil || !strings.Contains(err.Error(), "not root") {
		t.Errorf("BuildPlan for user root: err = %v, want a refusal", err)
	}
}

func TestWorkerPlan_RootWithYesInstallsAndLoadsTheDaemons(t *testing.T) {
	home := t.TempDir()
	r := NewFakeRunner()
	opts := testWorkerOptions(home)
	steps := planWorker(t, r, opts)
	// The fake runner copies nothing: put what `sudo install` of an untouched staged plist leaves.
	for _, d := range workerDaemons(opts) {
		placeInstalled(t, opts, d, "")
	}

	if _, err := RunPlan(context.Background(), steps, PlanOptions{Yes: true, IsRoot: true, Out: io.Discard}); err != nil {
		t.Fatalf("RunPlan: %v", err)
	}
	for _, d := range workerDaemons(opts) {
		staged, installed := daemonPaths(opts, d.Label)
		for _, want := range []string{
			"sudo install -o root -g wheel -m 0644 " + staged + " " + installed,
			"sudo launchctl bootout " + gui(d.Label),
			"sudo launchctl bootout system/" + d.Label,
			"sudo launchctl bootstrap system " + installed,
		} {
			if !r.CalledWith(want) {
				t.Errorf("missing %q; calls: %v", want, r.Calls)
			}
		}
	}
	if !r.CalledWith("sudo pmset -a disablesleep 1") {
		t.Error("root with --yes applies the other privileged steps too")
	}
	// bootstrap comes after the install and the UserName check.
	var order []string
	for _, c := range r.Calls {
		if c.Name == "sudo" && len(c.Args) > 0 && (c.Args[0] == "install" || c.Args[0] == "launchctl") && strings.Contains(c.String(), "com.grove.broker") {
			order = append(order, c.Args[0]+" "+c.Args[1])
		}
	}
	if len(order) < 3 || order[0] != "install -o" || order[len(order)-1] != "launchctl bootstrap" {
		t.Errorf("broker daemon calls out of order: %v", order)
	}
}

func TestWorkerPlan_NoSudoWithoutRootAndYes(t *testing.T) {
	for name, po := range map[string]PlanOptions{
		"not root":     {Yes: true, IsRoot: false, Out: io.Discard},
		"root, no yes": {Yes: false, IsRoot: true, Out: io.Discard},
	} {
		t.Run(name, func(t *testing.T) {
			r := NewFakeRunner()
			steps := planWorker(t, r, testWorkerOptions(t.TempDir()))
			if _, err := RunPlan(context.Background(), steps, po); err != nil {
				t.Fatalf("RunPlan: %v", err)
			}
			for _, c := range r.Calls {
				if c.Name == "sudo" {
					t.Errorf("sudo ran: %s", c.String())
				}
			}
		})
	}
}

// placeInstalled writes d's installed plist: what grove renders, plus extra.
func placeInstalled(t *testing.T, opts Options, d daemon, extra string) {
	t.Helper()
	plist, err := d.Render()
	if err != nil {
		t.Fatal(err)
	}
	_, installed := daemonPaths(opts, d.Label)
	if err := os.MkdirAll(filepath.Dir(installed), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(installed, []byte(plist+extra), 0o644); err != nil {
		t.Fatal(err)
	}
}

// The staged plist is the worker user's file: extra keys (GroupName wheel, another Label,
// SessionCreate), or any other changed byte, must never get loaded from the root-owned copy.
func TestWorkerDaemons_RefuseAPlistThatIsNotWhatGroveRenders(t *testing.T) {
	opts := testWorkerOptions(t.TempDir())
	d := workerDaemons(opts)[0]
	_, installed := daemonPaths(opts, d.Label)
	for name, mutate := range map[string]func(string) string{
		"GroupName": func(p string) string {
			return strings.Replace(p, "</dict>", "\t<key>GroupName</key>\n\t<string>wheel</string>\n</dict>", 1)
		},
		"another Label": func(p string) string { return strings.Replace(p, orchardWorkerLabel, "com.apple.other", 1) },
		"no UserName":   func(p string) string { return strings.Replace(p, "<key>UserName</key>", "<key>Nope</key>", 1) },
		"one byte":      func(p string) string { return p + " " },
	} {
		t.Run(name, func(t *testing.T) {
			r := NewFakeRunner()
			steps := planWorker(t, r, opts)
			plist, _ := d.Render()
			if err := os.MkdirAll(filepath.Dir(installed), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(installed, []byte(mutate(plist)), 0o644); err != nil {
				t.Fatal(err)
			}
			err := stepNamed(t, steps, "worker-daemons").Apply(context.Background())
			if err == nil || !strings.Contains(err.Error(), "not the plist grove renders") {
				t.Fatalf("Apply: err = %v, want a refusal", err)
			}
			if !r.CalledWith("sudo rm -f " + installed) {
				t.Error("the rejected copy must be removed")
			}
			for _, c := range r.Calls {
				if strings.Contains(c.String(), "launchctl bootstrap") {
					t.Errorf("a tampered daemon was loaded: %s", c.String())
				}
			}
		})
	}

	// A missing copy (the install did not happen) is refused too, and root is never a user.
	r := NewFakeRunner()
	steps := planWorker(t, r, opts)
	os.Remove(installed)
	if err := stepNamed(t, steps, "worker-daemons").Apply(context.Background()); err == nil {
		t.Error("no installed copy must be refused")
	}
}

func TestWorkerDaemonsRootScript(t *testing.T) {
	opts := testWorkerOptions(t.TempDir())
	step := stepNamed(t, planWorker(t, NewFakeRunner(), opts), "worker-daemons")
	script, err := step.Root(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range workerDaemons(opts) {
		staged, installed := daemonPaths(opts, d.Label)
		for _, want := range []string{
			"/usr/bin/install -o root -g wheel -m 0600 " + shQuote(staged) + " " + shQuote(installed),
			"/bin/chmod 0644 " + shQuote(installed),
			"/usr/bin/shasum -a 256 < " + shQuote(installed) + " | /usr/bin/cut -d' ' -f1)\" = " + shQuote(plistSHA256(d)),
			"{ /bin/rm -f " + shQuote(installed) + "; echo",
			"/bin/launchctl bootout " + gui(d.Label),
			"/bin/launchctl bootout system/" + d.Label,
			"/bin/launchctl bootstrap system " + shQuote(installed),
			"/bin/rm -f " + shQuote(legacyAgentPlist(opts, d.Label)),
		} {
			if !strings.Contains(script, want) {
				t.Errorf("root script lacks %q:\n%s", want, script)
			}
		}
		if len(plistSHA256(d)) != 64 {
			t.Errorf("%s: no expected hash", d.Label)
		}
	}
	if strings.Contains(script, "sudo") {
		t.Errorf("sudo inside the root script:\n%s", script)
	}
	// All daemons are installed and checked before anything is loaded.
	if strings.Index(script, "launchctl bootstrap") < strings.LastIndex(script, "shasum") {
		t.Errorf("a daemon is loaded before the hash check of the last one:\n%s", script)
	}
	// A root user is never rendered into a script.
	rootOpts := opts
	rootOpts.User = "root"
	if _, err := daemonsRootScript(rootOpts, "root", workerDaemons(opts)); err == nil {
		t.Error("a script for user root must be refused")
	}
}

func TestWorkerDaemonsCheck(t *testing.T) {
	r := NewFakeRunner()
	opts := testWorkerOptions(t.TempDir())
	step := stepNamed(t, planWorker(t, r, opts), "worker-daemons")
	ctx := context.Background()
	if ok, _ := step.Check(ctx); ok {
		t.Fatal("nothing is installed yet")
	}
	for _, d := range workerDaemons(opts) {
		plist, _ := d.Render()
		_, installed := daemonPaths(opts, d.Label)
		if err := os.MkdirAll(filepath.Dir(installed), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(installed, []byte(plist), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if ok, _ := step.Check(ctx); ok {
		t.Fatal("installed but not loaded")
	}
	r.Script("launchctl print system/com.grove.orchard-worker", FakeResult{Stdout: "program = " + workerWrapperPath(opts) + "\n"})
	r.Script("launchctl print system/com.grove.broker", FakeResult{Stdout: "program = " + groveExecutable(opts) + "\n"})
	if ok, err := step.Check(ctx); !ok || err != nil {
		t.Fatalf("installed and loaded: %v, %v", ok, err)
	}
	// An installed plist that is not what this grove renders is replaced.
	_, installed := daemonPaths(opts, brokerLabel)
	if err := os.WriteFile(installed, []byte("stale"), 0o644); err != nil {
		t.Fatal(err)
	}
	if ok, _ := step.Check(ctx); ok {
		t.Fatal("a stale installed plist must fail the check")
	}
}

func TestRetireLaunchAgents_WaitsForTheDaemon(t *testing.T) {
	r := NewFakeRunner()
	opts := testWorkerOptions(t.TempDir())
	ds := workerDaemons(opts)
	step := retireLaunchAgentsStep(r, opts, ds, newBackupSession(opts, io.Discard), io.Discard)
	ctx := context.Background()
	if ok, _ := step.Check(ctx); !ok {
		t.Fatal("no LaunchAgents: nothing to retire")
	}
	if err := os.MkdirAll(opts.LaunchAgentsDir(), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, d := range ds {
		if err := os.WriteFile(legacyAgentPlist(opts, d.Label), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if ok, _ := step.Check(ctx); ok {
		t.Fatal("LaunchAgents remain")
	}

	// The system job isn't loaded: removing the agent would leave no worker.
	r.Script("launchctl print system/com.grove.orchard-worker", FakeResult{Err: errors.New("Could not find service")})
	r.Script("launchctl print system/com.grove.broker", FakeResult{Err: errors.New("Could not find service")})
	if err := step.Apply(ctx); err != nil {
		t.Fatal(err)
	}
	for _, d := range ds {
		if _, err := os.Stat(legacyAgentPlist(opts, d.Label)); err != nil {
			t.Errorf("%s removed before its daemon was loaded", d.Label)
		}
	}
	for _, c := range r.Calls {
		if c.Name == "launchctl" && len(c.Args) > 0 && c.Args[0] == "bootout" {
			t.Errorf("an agent was booted out before its daemon was loaded: %s", c.String())
		}
	}

	// The worker's daemon is loaded; the broker's is not: only the worker's agent goes.
	r.Script("launchctl print system/com.grove.orchard-worker", FakeResult{Stdout: "program = " + workerWrapperPath(opts) + "\n"})
	if err := step.Apply(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(legacyAgentPlist(opts, orchardWorkerLabel)); !os.IsNotExist(err) {
		t.Errorf("worker LaunchAgent should be gone, stat err = %v", err)
	}
	if _, err := os.Stat(legacyAgentPlist(opts, brokerLabel)); err != nil {
		t.Errorf("broker LaunchAgent removed early: %v", err)
	}
	if !r.CalledWith("launchctl bootout " + gui(orchardWorkerLabel)) {
		t.Error("the worker's agent should be unloaded from the user's session")
	}
}

func TestRestartDaemon(t *testing.T) {
	ctx := context.Background()
	const print = "launchctl print system/com.grove.broker"

	r := NewFakeRunner()
	r.Script(print, FakeResult{Stdout: "com.grove.broker = {\n\tactive count = 1\n\tpid = 912\n\tstate = running\n}\n"})
	restartDaemon(ctx, r, brokerLabel)
	if !r.CalledWith("kill -TERM 912") {
		t.Errorf("a running daemon is sent SIGTERM; calls: %v", r.Calls)
	}

	r = NewFakeRunner()
	r.Script(print, FakeResult{Err: errors.New("Could not find service")})
	restartDaemon(ctx, r, brokerLabel)
	r2 := NewFakeRunner()
	r2.Script(print, FakeResult{Stdout: "com.grove.broker = {\n\tstate = waiting\n}\n"})
	restartDaemon(ctx, r2, brokerLabel)
	for _, rr := range []*FakeRunner{r, r2} {
		for _, c := range rr.Calls {
			if c.Name == "kill" || (c.Name == "launchctl" && c.Args[0] != "print") {
				t.Errorf("a daemon that is not running is left alone, ran: %s", c.String())
			}
		}
	}
}

func TestWorkerPlan_CredentialChangeRestartsTheRunningWorker(t *testing.T) {
	r := NewFakeRunner()
	r.Script("launchctl print system/com.grove.orchard-worker", FakeResult{Stdout: "pid = 77\n"})
	opts := testWorkerOptions(t.TempDir())
	steps := planWorker(t, r, opts)
	if err := stepNamed(t, steps, "worker-bootstrap-credential").Apply(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !r.CalledWith("kill -TERM 77") {
		t.Error("a new bootstrap credential must restart the running worker")
	}
}

func TestWorkerPlan_MovesTheWorkerCredentialOutOfKeychain(t *testing.T) {
	home := t.TempDir()
	opts := testWorkerOptions(home)
	opts.Token = ""
	r := NewFakeRunner()
	r.Script("/usr/bin/security find-generic-password -a test-worker -s "+orchardWorkerKeychainService+" -w", FakeResult{Stdout: "old-keychain-token\n"})
	if err := os.MkdirAll(filepath.Dir(workerWrapperPath(opts)), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(workerWrapperPath(opts), []byte(workerWrapper(opts, "/x/orchard")), 0o700); err != nil {
		t.Fatal(err)
	}
	steps := planWorker(t, r, opts)
	step := stepNamed(t, steps, "worker-bootstrap-credential")
	if ok, _ := step.Check(context.Background()); ok {
		t.Fatal("no credential file yet")
	}
	if err := step.Apply(context.Background()); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(credentialPath(opts, workerBootstrapCredentialName)); err != nil || string(b) != "old-keychain-token\n" {
		t.Fatalf("credential file = %q, %v", b, err)
	}
	if ok, _ := step.Check(context.Background()); !ok {
		t.Error("with the file in place a re-run without --token is satisfied")
	}
	for _, c := range r.Calls {
		if strings.Contains(c.String(), "old-keychain-token") || strings.Contains(c.String(), "delete-generic-password") {
			t.Errorf("unexpected call: %s", c.String())
		}
	}

	// A Keychain that can't be read from this shell: the error says what to do.
	r = NewFakeRunner()
	r.Script("/usr/bin/security find-generic-password -a test-worker -s "+orchardWorkerKeychainService+" -w", FakeResult{Err: errors.New("User interaction is not allowed")})
	err := stepNamed(t, planWorker(t, r, opts), "worker-bootstrap-credential").Apply(context.Background())
	if err == nil || !strings.Contains(err.Error(), "security unlock-keychain") || !strings.Contains(err.Error(), "grove setup") {
		t.Errorf("err = %v, want a hint to unlock the Keychain or run grove setup", err)
	}
}

func TestWorkerPlan_RegistryLoginRewritesAMissingCredentialFile(t *testing.T) {
	// An install from before the file existed has the marker but not the file the daemon needs.
	home := t.TempDir()
	opts := testWorkerOptions(home)
	opts.RegistryUser, opts.RegistryToken = "gm2211", "ghp_tok"
	if err := os.MkdirAll(opts.ConfigDir(), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(registryLoginMarkerPath(opts, "ghcr.io"), []byte("gm2211 ghcr.io\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	step := stepNamed(t, planWorker(t, NewFakeRunner(), opts), "registry-login:ghcr.io")
	if ok, _ := step.Check(context.Background()); ok {
		t.Fatal("the credential file is missing")
	}
	if err := step.Apply(context.Background()); err != nil {
		t.Fatal(err)
	}
	if ok, _ := step.Check(context.Background()); !ok {
		t.Fatal("satisfied once both the marker and the file match")
	}
	if err := writeSecretFile(credentialPath(opts, registryCredentialName), "gm2211\nother\n"); err != nil {
		t.Fatal(err)
	}
	if ok, _ := step.Check(context.Background()); ok {
		t.Fatal("a rotated token must log in again")
	}

	// A newline would turn one value into two lines the wrapper reads as two values.
	opts.RegistryToken = "a\nb"
	if err := stepNamed(t, planWorker(t, NewFakeRunner(), opts), "registry-login:ghcr.io").Apply(context.Background()); err == nil {
		t.Error("a multi-line token must be refused")
	}
}

// TestWorkerPlan_SecretsNeverLeak runs the whole plan with every kind of secret and looks for them
// everywhere a secret must not be: argv, stdin of anything but `tart login`, plists, the wrapper,
// and the plan's printed text.
func TestWorkerPlan_SecretsNeverLeak(t *testing.T) {
	home := t.TempDir()
	opts := testWorkerOptions(home)
	opts.ServerURL = "http://100.64.0.9:6130"
	opts.BrokerToken = "grove_broker-secret-3c1d"
	opts.RegistryUser, opts.RegistryToken = "gm2211", "ghp_registry-secret-77"
	opts.LookPath = lookPathOnly("tailscale", "grove")
	secrets := []string{opts.Token, opts.BrokerToken, opts.RegistryToken}

	r := NewFakeRunner()
	steps := planWorker(t, r, opts)
	var printed strings.Builder
	for _, s := range steps {
		printed.WriteString(s.Description)
	}
	var out strings.Builder
	if _, err := RunPlan(context.Background(), steps, PlanOptions{Out: &out}); err != nil {
		t.Fatalf("RunPlan: %v", err)
	}
	printed.WriteString(out.String())

	for _, c := range r.Calls {
		for _, s := range secrets {
			if strings.Contains(c.String(), s) {
				t.Errorf("secret reached argv: %s", c.String())
			}
			if strings.Contains(c.Stdin, s) && !(c.Name == "tart" && s == opts.RegistryToken) {
				t.Errorf("secret on stdin of %s", c.String())
			}
		}
	}
	files := []string{workerWrapperPath(opts)}
	for _, d := range workerDaemons(opts) {
		staged, _ := daemonPaths(opts, d.Label)
		files = append(files, staged)
	}
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range secrets {
			if strings.Contains(string(b), s) {
				t.Errorf("secret in %s", f)
			}
		}
	}
	for _, s := range secrets {
		if strings.Contains(printed.String(), s) {
			t.Errorf("secret in the plan's printed text")
		}
	}
	// ...and they are where they belong.
	for name, want := range map[string]string{
		workerBootstrapCredentialName: opts.Token + "\n",
		brokerCredentialName:          opts.BrokerToken + "\n",
		registryCredentialName:        "gm2211\n" + opts.RegistryToken + "\n",
	} {
		p := credentialPath(opts, name)
		info, err := os.Stat(p)
		if err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("%s: %v, %v", p, info, err)
		}
		if b, _ := os.ReadFile(p); string(b) != want {
			t.Errorf("%s = %q", p, b)
		}
	}
}

// TestWorkerWrapper_RunsOrchardWithTheCredentials executes the wrapper with a stand-in Orchard to
// prove the shell does what the template says: the bootstrap file arrives on stdin, and the
// registry file's two lines become Tart's environment variables.
func TestWorkerWrapper_RunsOrchardWithTheCredentials(t *testing.T) {
	zsh, err := exec.LookPath("zsh")
	if err != nil {
		t.Skip("no zsh")
	}
	home := t.TempDir()
	opts := testWorkerOptions(home)
	// Never the test binary itself (the default grove): the wrapper runs `grove broker pull-login`.
	opts.GroveBin = filepath.Join(home, "grove")
	if err := os.WriteFile(opts.GroveBin, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	orchard := filepath.Join(home, "orchard")
	if err := os.WriteFile(orchard, []byte("#!/bin/sh\necho \"args: $*\"\necho \"tart: $TART_REGISTRY_USERNAME / $TART_REGISTRY_PASSWORD\"\necho \"stdin: $(cat)\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := writeSecretFile(credentialPath(opts, workerBootstrapCredentialName), "bootstrap-123\n"); err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(home, "wrapper.zsh")
	if err := os.WriteFile(script, []byte(workerWrapper(opts, orchard)), 0o700); err != nil {
		t.Fatal(err)
	}
	// Without the headless Tart shim the wrapper refuses to start (see the fail-closed test).
	if err := os.MkdirAll(groveTartBinDir(opts), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(groveTartShimPath(opts), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	run := func() string {
		cmd := exec.Command(zsh, script)
		cmd.Env = []string{"HOME=" + home}
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("wrapper: %v\n%s", err, out)
		}
		return string(out)
	}

	out := run()
	if !strings.Contains(out, "stdin: bootstrap-123") || !strings.Contains(out, "tart:  / \n") {
		t.Errorf("without a registry login:\n%s", out)
	}
	if strings.Contains(out[:strings.Index(out, "tart:")], "bootstrap-123") {
		t.Errorf("the credential reached argv:\n%s", out)
	}
	// On Apple silicon the wrapper advertises the Mac's GPU (compute.Label*), parsed from the real
	// sysctl and ioreg; anywhere else it adds nothing.
	if runtime.GOOS == "darwin" && runtime.GOARCH == "arm64" {
		if !regexp.MustCompile(`--labels gpu=metal,gpu-memory-mib=[1-9][0-9]*(,gpu-model=[a-z0-9-]+)?(,gpu-cores=[0-9]+)? `).MatchString(out) {
			t.Errorf("no GPU label on Apple silicon:\n%s", out)
		}
	} else if strings.Contains(out, "gpu=") {
		t.Errorf("a GPU label off Apple silicon:\n%s", out)
	}
	if err := writeSecretFile(credentialPath(opts, registryCredentialName), "gm2211\nghp_tok en\n"); err != nil {
		t.Fatal(err)
	}
	if out := run(); !strings.Contains(out, "tart: gm2211 / ghp_tok en\n") {
		t.Errorf("with a registry login:\n%s", out)
	}
}

func TestWorkerWrapper_FailsClosedWithoutHeadlessTart(t *testing.T) {
	zsh, err := exec.LookPath("zsh")
	if err != nil {
		t.Skip("no zsh")
	}
	home := t.TempDir()
	opts := testWorkerOptions(home)
	// Never the test binary itself (the default grove): the wrapper runs `grove broker pull-login`.
	opts.GroveBin = filepath.Join(home, "grove")
	if err := os.WriteFile(opts.GroveBin, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	orchard := filepath.Join(home, "orchard")
	if err := os.WriteFile(orchard, []byte("#!/bin/sh\necho orchard-ran\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(home, "wrapper.zsh")
	if err := os.WriteFile(script, []byte(workerWrapper(opts, orchard)), 0o700); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(zsh, script)
	cmd.Env = []string{"HOME=" + home}
	out, err := cmd.CombinedOutput()
	var ee *exec.ExitError
	if !errors.As(err, &ee) || ee.ExitCode() != 78 {
		t.Fatalf("want exit 78, got %v\n%s", err, out)
	}
	if strings.Contains(string(out), "orchard-ran") || !strings.Contains(string(out), "grove install --role worker") {
		t.Errorf("must not start Orchard, must say how to fix:\n%s", out)
	}
}

// A bootout finishes asynchronously, so the root script must wait for launchd to unload each job
// before bootstrapping it again ("Bootstrap failed: 5: Input/output error" otherwise), and retry once.
func TestSystemReloadRoot_WaitsForUnloadThenBootstraps(t *testing.T) {
	opts := testWorkerOptions(t.TempDir())
	script, err := daemonsRootScript(opts, "worker", workerDaemons(opts))
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range workerDaemons(opts) {
		_, installed := daemonPaths(opts, d.Label)
		bootout := strings.Index(script, "/bin/launchctl bootout system/"+d.Label)
		wait := strings.Index(script, "while /bin/launchctl print system/"+d.Label+" >/dev/null 2>&1 && [ \"$i\" -lt 20 ]")
		bootstrap := strings.Index(script, "/bin/launchctl bootstrap system "+shQuote(installed)+" || { /bin/sleep 2; /bin/launchctl bootstrap system "+shQuote(installed)+"; }")
		if bootout < 0 || wait < 0 || bootstrap < 0 || !(bootout < wait && wait < bootstrap) {
			t.Errorf("%s: want bootout, then wait for unload, then bootstrap with one retry (%d, %d, %d):\n%s", d.Label, bootout, wait, bootstrap, script)
		}
	}
}

// A macOS guest needs the worker user's login session (its Secure Enclave host key); without one the
// doctor warns, and never fails, since Linux VMs run fine.
func TestCheckLoginSession(t *testing.T) {
	opts := Options{GOOS: "darwin", User: "argos"}
	target := fmt.Sprintf("launchctl print gui/%d", opts.workerUID())

	r := NewFakeRunner()
	if res := checkLoginSession(context.Background(), r, opts); !res.OK || res.Warn {
		t.Errorf("logged in: want a plain pass, got %+v", res)
	}
	if !r.CalledWith(target) {
		t.Errorf("must ask launchd for the worker user's GUI domain; calls: %v", r.Calls)
	}

	r = NewFakeRunner()
	r.Script(target, FakeResult{Err: errors.New("Could not find domain")})
	res := checkLoginSession(context.Background(), r, opts)
	if !res.OK || !res.Warn || !strings.Contains(res.Detail, "Failed to get current host key") {
		t.Errorf("no session: want a warning naming the macOS VM error, got %+v", res)
	}
}

// A worker daemon gets its own security session (SessionCreate), so tart run is never attached to
// the console user's login session (where it checked in as a foreground app and flashed in their
// Dock). A rootless LaunchAgent already runs in its own user's session and doesn't set it.
func TestWorkerDaemons_OwnSecuritySession(t *testing.T) {
	opts := testWorkerOptions(t.TempDir())
	for _, d := range workerDaemons(opts) {
		plist, err := d.Render()
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(plist, "<key>SessionCreate</key>\n\t<true/>") {
			t.Errorf("%s daemon lacks SessionCreate:\n%s", d.Label, plist)
		}
		agent, err := RenderLaunchAgent(d.Spec)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(agent, "SessionCreate") {
			t.Errorf("%s LaunchAgent must not set SessionCreate:\n%s", d.Label, agent)
		}
	}
}

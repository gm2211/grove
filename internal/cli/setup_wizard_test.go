package cli

import (
	"bytes"
	"context"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/gm2211/grove/internal/install"
	"github.com/gm2211/grove/internal/tui"
)

// cltRunner is a Mac whose Command Line Tools appear once `xcode-select --install` ran.
type cltRunner struct {
	*install.FakeRunner
	dir       string
	installed bool
}

func (c *cltRunner) Run(ctx context.Context, name string, args ...string) (string, string, error) {
	if name == "/usr/bin/xcode-select" && len(args) == 1 && args[0] == "-p" {
		c.FakeRunner.Calls = append(c.FakeRunner.Calls, install.Call{Name: name, Args: args})
		if c.installed {
			return c.dir + "\n", "", nil
		}
		return "", "", io.EOF
	}
	return c.FakeRunner.Run(ctx, name, args...)
}

func (c *cltRunner) RunAttached(ctx context.Context, name string, args ...string) error {
	if name == "/usr/bin/xcode-select" && len(args) == 1 && args[0] == "--install" {
		c.installed = true
	}
	return c.FakeRunner.RunAttached(ctx, name, args...)
}

func wizardCmd(t *testing.T, input string, terminal bool) (*cobra.Command, *bytes.Buffer) {
	t.Helper()
	var out bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetIn(strings.NewReader(input))
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetContext(context.Background())
	oldTerm, oldPr, oldYes, oldPoll, oldUser := stdinIsTerminal, wizardPrompter, setupYes, cltPoll, wizardCurrentUser
	pr := &tui.Prompter{In: strings.NewReader(input), Out: &out}
	t.Cleanup(func() {
		stdinIsTerminal, wizardPrompter, setupYes, cltPoll, wizardCurrentUser = oldTerm, oldPr, oldYes, oldPoll, oldUser
	})
	stdinIsTerminal = func() bool { return terminal }
	wizardPrompter = func(*cobra.Command) *tui.Prompter { return pr }
	wizardCurrentUser = func() string { return "giulio" }
	setupYes = false
	cltPoll = time.Millisecond
	return cmd, &out
}

// A Mac without the Command Line Tools gets Apple's installer started and setup waits for it.
func TestPrerequisitesInstallCommandLineTools(t *testing.T) {
	cmd, out := wizardCmd(t, "n\n", true)
	r := &cltRunner{FakeRunner: install.NewFakeRunner(), dir: t.TempDir()}
	old, oldX := wizardRunner, xcodeAppExists
	t.Cleanup(func() { wizardRunner, xcodeAppExists = old, oldX })
	wizardRunner, xcodeAppExists = r, func() bool { return false }

	if err := runPrerequisites(cmd, "darwin", true); err != nil {
		t.Fatalf("runPrerequisites: %v\n%s", err, out)
	}
	if !r.CalledWith("/usr/bin/xcode-select --install") {
		t.Fatal("xcode-select --install never ran")
	}
	if !strings.Contains(out.String(), "Command Line Tools installed") || !strings.Contains(out.String(), "xcode-app") {
		t.Errorf("output:\n%s", out)
	}
	if r.CalledWith("/usr/bin/open " + install.XcodeAppStoreURL) {
		t.Error("opened the App Store though the answer was no")
	}

	// A re-run finds them: [ok], nothing started.
	r.Calls = nil
	out.Reset()
	if err := runPrerequisites(cmd, "darwin", false); err != nil {
		t.Fatal(err)
	}
	if r.CalledWith("/usr/bin/xcode-select --install") || !strings.Contains(out.String(), "[ok]    xcode-clt") {
		t.Fatalf("re-run:\n%s", out)
	}
}

// Unattended, setup can't click Apple's dialog: it says what to do and starts nothing.
func TestPrerequisitesUnattendedWithoutCommandLineTools(t *testing.T) {
	cmd, _ := wizardCmd(t, "", false)
	r := &cltRunner{FakeRunner: install.NewFakeRunner(), dir: t.TempDir()}
	old := wizardRunner
	t.Cleanup(func() { wizardRunner = old })
	wizardRunner = r
	err := runPrerequisites(cmd, "darwin", true)
	if err == nil || !strings.Contains(err.Error(), "xcode-select --install") {
		t.Fatalf("err = %v", err)
	}
	if r.CalledWith("/usr/bin/xcode-select --install") {
		t.Fatal("started the installer with nobody to click it")
	}
}

// An admin's first setup offers a dedicated account; a new Mac account is made by sysadminctl,
// which asks for its password itself: grove never prompts for one or passes one.
func TestChooseAccountCreatesDedicatedMacAccount(t *testing.T) {
	cmd, out := wizardCmd(t, "d\nnew\ngrove-ci-test-nonexistent\n", true)
	fr := install.NewFakeRunner()
	fr.Script("/usr/bin/id -Gn", install.FakeResult{Stdout: "staff admin\n"})
	fr.Script("/usr/bin/dscl . -list /Users UniqueID", install.FakeResult{Stdout: "_www 70\ngiulio 501\nargos 502\n"})
	fr.Script("/usr/bin/dscl . -read /Groups/admin GroupMembership", install.FakeResult{Stdout: "GroupMembership: root giulio\n"})
	old := wizardRunner
	t.Cleanup(func() { wizardRunner = old })
	wizardRunner = fr

	got, err := chooseAccount(cmd, "darwin")
	if err != nil {
		t.Fatalf("chooseAccount: %v\n%s", err, out)
	}
	if got != "grove-ci-test-nonexistent" {
		t.Fatalf("account = %q", got)
	}
	want := "/usr/bin/sudo /usr/sbin/sysadminctl -addUser grove-ci-test-nonexistent -fullName Grove worker -password -"
	if !fr.CalledWith(want) {
		t.Fatalf("calls %v; want %q", fr.Calls, want)
	}
	for _, c := range fr.Calls {
		if c.Stdin != "" {
			t.Errorf("%s was fed stdin: grove must not hold the password", c)
		}
	}
	if !strings.Contains(out.String(), "never sees or stores it") {
		t.Errorf("no word on the password:\n%s", out)
	}
}

// Picking an existing standard account uses it; admins and this account aren't offered.
func TestChooseAccountExisting(t *testing.T) {
	cmd, out := wizardCmd(t, "d\n1\n", true)
	fr := install.NewFakeRunner()
	fr.Script("/usr/bin/id -Gn", install.FakeResult{Stdout: "staff admin\n"})
	fr.Script("/usr/bin/dscl . -list /Users UniqueID", install.FakeResult{Stdout: "_www 70\ngiulio 501\nargos 502\nboss 503\n"})
	fr.Script("/usr/bin/dscl . -read /Groups/admin GroupMembership", install.FakeResult{Stdout: "GroupMembership: root giulio boss\n"})
	old := wizardRunner
	t.Cleanup(func() { wizardRunner = old })
	wizardRunner = fr
	// AdminAccounts keeps only accounts that exist here; on the test machine boss doesn't, so it
	// may be listed: only argos must be, and giulio must not.
	got, err := chooseAccount(cmd, "darwin")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if strings.Contains(out.String(), "use giulio") {
		t.Errorf("offered this account as a dedicated one:\n%s", out)
	}
	if got != "argos" {
		t.Fatalf("account = %q\n%s", got, out)
	}
	if fr.CalledWith("/usr/bin/sudo") {
		t.Error("created an account")
	}
}

// A standard account, or an unattended run, is never asked: the worker runs as it, as before.
func TestChooseAccountNotAskedWithoutAdminOrTerminal(t *testing.T) {
	for _, tc := range []struct {
		groups   string
		terminal bool
	}{{"staff", true}, {"staff admin", false}} {
		cmd, out := wizardCmd(t, "", tc.terminal)
		fr := install.NewFakeRunner()
		fr.Script("/usr/bin/id -Gn", install.FakeResult{Stdout: tc.groups})
		old := wizardRunner
		wizardRunner = fr
		got, err := chooseAccount(cmd, "darwin")
		wizardRunner = old
		if err != nil || got != "" || out.Len() != 0 {
			t.Errorf("groups %q terminal %v: account %q err %v out %q", tc.groups, tc.terminal, got, err, out)
		}
	}
}

func TestCreateAccountCommand(t *testing.T) {
	if _, err := install.CreateAccountCommand("darwin", "root"); err == nil {
		t.Error("root accepted")
	}
	if _, err := install.CreateAccountCommand("linux", "a b"); err == nil {
		t.Error("a name with a space accepted")
	}
	argv, err := install.CreateAccountCommand("linux", "grove")
	if err != nil || strings.Join(argv, " ") != "/usr/sbin/useradd --create-home --shell /bin/bash --comment Grove control plane grove" {
		t.Fatalf("linux argv %v %v", argv, err)
	}
	for _, a := range argv {
		if strings.Contains(a, "pass") {
			t.Errorf("useradd given a password: %v", argv)
		}
	}
}

// On Linux, linger is a reconcilable step: off, setup turns it on through sudo; on, [ok].
func TestLingerStep(t *testing.T) {
	cmd, out := wizardCmd(t, "", true)
	fr := install.NewFakeRunner()
	fr.Script("loginctl show-user grove --property=Linger --value", install.FakeResult{Stdout: "no\n"})
	old := wizardRunner
	t.Cleanup(func() { wizardRunner = old })
	wizardRunner = fr
	if _, err := install.RunPlan(cmd.Context(), []install.Step{lingerStep(cmd, "grove")}, install.PlanOptions{Yes: true, Out: out}); err != nil {
		t.Fatal(err)
	}
	if !fr.CalledWith("/usr/bin/sudo loginctl enable-linger grove") {
		t.Fatalf("calls %v", fr.Calls)
	}
	fr.Calls = nil
	fr.Script("loginctl show-user grove --property=Linger --value", install.FakeResult{Stdout: "yes\n"})
	if _, err := install.RunPlan(cmd.Context(), []install.Step{lingerStep(cmd, "grove")}, install.PlanOptions{Yes: true, Out: out}); err != nil {
		t.Fatal(err)
	}
	if fr.CalledWith("/usr/bin/sudo loginctl enable-linger grove") {
		t.Fatal("re-enabled linger that was on")
	}
}

// Re-running setup on a Linux control plane reconciles it under this account: no account
// question, the control-plane plan, then health.
func TestSetupLinuxReconcilesInstalledControlPlane(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("GROVE_CONFIG", dir+"/config.yaml")
	if err := writeFile(dir+"/config.yaml", "server:\n  listen: 0.0.0.0:6130\n"); err != nil {
		t.Fatal(err)
	}
	cmd, out := wizardCmd(t, "", true)
	fr := install.NewFakeRunner()
	fr.Script("loginctl show-user giulio --property=Linger --value", install.FakeResult{Stdout: "yes\n"})
	fr.Script("/usr/bin/id -Gn", install.FakeResult{Stdout: "giulio sudo\n"})
	var applied []install.Options
	oldR, oldOS, oldApply, oldHealth, oldUpdate := wizardRunner, runtimeOS, setupControlPlaneApply, setupHealth, setupUpdate
	t.Cleanup(func() {
		wizardRunner, runtimeOS, setupControlPlaneApply, setupHealth, setupUpdate = oldR, oldOS, oldApply, oldHealth, oldUpdate
	})
	wizardRunner, runtimeOS = fr, func() string { return "linux" }
	setupUpdate = func(context.Context, io.Writer) {}
	setupControlPlaneApply = func(_ *cobra.Command, o install.Options) (install.RootOutcome, error) {
		applied = append(applied, o)
		return install.RootNone, nil
	}
	setupHealth = func(context.Context, io.Writer) ([]install.CheckResult, error) { return nil, nil }
	if err := runSetup(cmd, nil); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if len(applied) != 1 || applied[0].Role != install.RoleControlPlane {
		t.Fatalf("applied %+v", applied)
	}
	if strings.Contains(out.String(), "Which account") {
		t.Errorf("asked for an account on a re-run:\n%s", out)
	}
}

func writeFile(path, content string) error { return os.WriteFile(path, []byte(content), 0o600) }

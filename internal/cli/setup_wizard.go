package cli

// The guided half of `grove setup`: what a machine needs before grove's own plan can run, that
// grove can check but a person finishes (Apple's Command Line Tools installer, the account the
// worker or control plane runs as, systemd linger). Each is an install.Step whose Check runs every
// time, so a re-run prints [ok] for what is done and asks nothing about it. Only a first setup asks
// which account to use; a re-run finds the installed one.
//
// No step ever sees or stores a login password: a new Mac account's password goes into
// sysadminctl's own prompt (sysadminctl -password -), and a Linux account gets none.

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"os/user"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/gm2211/grove/internal/config"
	"github.com/gm2211/grove/internal/install"
	"github.com/gm2211/grove/internal/tui"
)

// Seams for tests.
var (
	wizardRunner    install.Runner = install.ExecRunner{}
	wizardPrompters                = map[*cobra.Command]*tui.Prompter{}
	// wizardPrompter is one prompter per command, so answers buffered for one question stay for
	// the next.
	wizardPrompter = func(cmd *cobra.Command) *tui.Prompter {
		if p, ok := wizardPrompters[cmd]; ok {
			return p
		}
		p := doctorPrompts(bufio.NewReader(cmd.InOrStdin()), cmd.OutOrStdout())
		wizardPrompters[cmd] = p
		return p
	}
	wizardCurrentUser = func() string {
		if u, err := user.Current(); err == nil {
			return u.Username
		}
		return os.Getenv("USER")
	}
	xcodeAppExists = func() bool { _, err := os.Stat(install.XcodeAppPath); return err == nil }
	// cltWait is how long setup waits for Apple's installer, and how often it looks.
	cltWait, cltPoll = 45 * time.Minute, 5 * time.Second
)

// guided reports whether setup may ask questions: a terminal, and no --yes.
func guided() bool { return stdinIsTerminal() && !setupYes }

// prerequisiteSteps are the checks every `grove setup` on goos runs before anything else.
func prerequisiteSteps(cmd *cobra.Command, goos string, first bool) []install.Step {
	if goos != "darwin" {
		return nil
	}
	r, out := wizardRunner, cmd.OutOrStdout()
	steps := []install.Step{{
		Name:        "xcode-clt",
		Description: "Install Apple's Command Line Tools (Homebrew, git and Tart's install need them): `xcode-select --install`, then wait for Apple's installer.",
		Check:       func(ctx context.Context) (bool, error) { return install.XcodeCLTInstalled(ctx, r), nil },
		Apply: func(ctx context.Context) error {
			if !guided() {
				return errors.New("the Command Line Tools are not installed: run `xcode-select --install`, click Install in the dialog, then run `grove setup` again")
			}
			if err := r.RunAttached(ctx, "/usr/bin/xcode-select", "--install"); err != nil {
				fmt.Fprintf(out, "  (xcode-select --install: %v; if no dialog appeared, open Software Update)\n", err)
			}
			fmt.Fprintf(out, "  A macOS dialog asks to install the Command Line Tools: click Install. Waiting up to %d minutes...\n", int(cltWait/time.Minute))
			deadline := time.Now().Add(cltWait)
			for !install.XcodeCLTInstalled(ctx, r) {
				if time.Now().After(deadline) {
					return errors.New("the Command Line Tools did not finish installing; run `grove setup` again once they have")
				}
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-time.After(cltPoll):
				}
			}
			fmt.Fprintln(out, "  Command Line Tools installed.")
			return nil
		},
	}}
	steps = append(steps, install.Step{
		Name:        "xcode-app",
		Description: "Full Xcode is optional: only pools with hostXcode, and app builds, need it (" + install.XcodeAppPath + ").",
		Check:       func(context.Context) (bool, error) { return xcodeAppExists(), nil },
		Apply: func(ctx context.Context) error {
			if !first || !guided() {
				return nil // a note, never a blocker, and asked about only once
			}
			yes, err := wizardPrompter(cmd).Confirm("Open Xcode's App Store page now? (it installs in the background; setup goes on)", false)
			if err == nil && yes {
				_ = r.RunAttached(ctx, "/usr/bin/open", install.XcodeAppStoreURL)
			}
			return nil
		},
	})
	return steps
}

// runPrerequisites runs the prerequisite steps as a short plan of their own.
func runPrerequisites(cmd *cobra.Command, goos string, first bool) error {
	steps := prerequisiteSteps(cmd, goos, first)
	if len(steps) == 0 {
		return nil
	}
	out := cmd.OutOrStdout()
	fmt.Fprintln(out, "Before grove's own steps, this Mac needs:")
	_, err := install.RunPlan(cmd.Context(), steps, install.PlanOptions{Yes: true, Out: out})
	fmt.Fprintln(out)
	return err
}

const (
	acctThis      = "this"
	acctCreate    = "new"
	dedicatedName = "grove"
)

// chooseAccount is the first setup's question: which account runs the worker (or, on Linux, the
// control plane). It returns "" for this account. Only an admin is asked: a standard account can't
// set another account up, so it is the one. Unattended, it stays this account, as before.
func chooseAccount(cmd *cobra.Command, goos string) (string, error) {
	ctx, r, out := cmd.Context(), wizardRunner, cmd.OutOrStdout()
	me := wizardCurrentUser()
	if !guided() || !canAdminister(ctx, r, goos) {
		return "", nil
	}
	what := "worker"
	if goos != "darwin" {
		what = "control plane"
	}
	pr := wizardPrompter(cmd)
	pick, err := pr.Select(fmt.Sprintf("Which account should this machine's grove %s run as?", what), []tui.Choice{
		{Key: "d", Label: "a dedicated standard account (recommended: jobs never run as you or near your files)"},
		{Key: "m", Label: "this account (" + me + ")"},
	})
	if err != nil {
		return "", err
	}
	if pick == "m" {
		return "", nil
	}
	accounts, err := install.StandardAccounts(ctx, r, goos)
	if err != nil {
		return "", err
	}
	var choices []tui.Choice
	for i, a := range accounts {
		if a == me {
			continue
		}
		choices = append(choices, tui.Choice{Key: strconv.Itoa(i + 1), Label: "use " + a})
	}
	choices = append(choices, tui.Choice{Key: acctCreate, Label: "create a new account"})
	if len(choices) > 1 {
		// An existing one first: the usual re-run of a first setup that stopped half way.
		if pick, err = pr.Select("Which account?", choices); err != nil {
			return "", err
		}
	} else {
		pick = acctCreate
	}
	if pick != acctCreate {
		for i, a := range accounts {
			if strconv.Itoa(i+1) == pick {
				return a, nil
			}
		}
		return "", fmt.Errorf("no account %q", pick)
	}
	name, err := pr.Input("Name for the new account", dedicatedName)
	if err != nil {
		return "", err
	}
	argv, err := install.CreateAccountCommand(goos, name)
	if err != nil {
		return "", err
	}
	if _, lerr := user.Lookup(name); lerr == nil {
		fmt.Fprintf(out, "%s already exists; using it.\n", name)
		return name, nil
	}
	if goos == "darwin" {
		fmt.Fprintf(out, "Creating the standard account %s with sysadminctl (through sudo). It asks for the new account's\n"+
			"password itself: grove never sees or stores it. Keep it somewhere safe: macOS VMs need %s's login\n"+
			"keychain unlocked after every reboot (Map: Unlock keychain), and that takes this password.\n", name, name)
	} else {
		fmt.Fprintf(out, "Creating the account %s with useradd (through sudo). It gets no password: grove runs as it with sudo -u.\n", name)
	}
	if err := r.RunAttached(ctx, "/usr/bin/sudo", argv...); err != nil {
		return "", fmt.Errorf("create account %s: %w", name, err)
	}
	return name, nil
}

// canAdminister reports whether this account can set another one up: an admin on a Mac, a member
// of sudo or wheel on Linux.
func canAdminister(ctx context.Context, r install.Runner, goos string) bool {
	groups, _, err := r.Run(ctx, "/usr/bin/id", "-Gn")
	if err != nil {
		return false
	}
	for _, g := range strings.Fields(groups) {
		if g == "admin" && goos == "darwin" || (g == "sudo" || g == "wheel") && goos != "darwin" {
			return true
		}
	}
	return false
}

// lingerStep keeps account's systemd --user services (the control plane) running with nobody
// logged in and starts them at boot.
func lingerStep(cmd *cobra.Command, account string) install.Step {
	r := wizardRunner
	return install.Step{
		Name:        "linger",
		Description: fmt.Sprintf("Let %s's grove services run with nobody logged in and start at boot (`sudo loginctl enable-linger %s`).", account, account),
		Check:       func(ctx context.Context) (bool, error) { return install.LingerEnabled(ctx, r, account), nil },
		Apply: func(ctx context.Context) error {
			if !stdinIsTerminal() {
				return fmt.Errorf("run `sudo loginctl enable-linger %s`, then `grove setup` again", account)
			}
			return r.RunAttached(ctx, "/usr/bin/sudo", "loginctl", "enable-linger", account)
		},
	}
}

// runSetupLinux is `grove setup` on Linux: this machine becomes (or, re-run, is reconciled as)
// the control plane, under this account or a dedicated one.
func runSetupLinux(cmd *cobra.Command) error {
	out := cmd.OutOrStdout()
	installed := controlPlaneInstalledHere()
	if installed {
		fmt.Fprintln(out, "This machine is already a grove control plane. Reconciling: checking every setup step and changing only what differs.")
		setupUpdate(cmd.Context(), out)
	}
	account := ""
	if !installed {
		var err error
		if account, err = chooseAccount(cmd, "linux"); err != nil {
			return err
		}
	}
	target := account
	if target == "" {
		target = wizardCurrentUser()
	}
	if _, err := install.RunPlan(cmd.Context(), []install.Step{lingerStep(cmd, target)}, install.PlanOptions{Yes: true, Out: out}); err != nil {
		// Not fatal: the control plane runs while someone is logged in, and doctor keeps saying so.
		fmt.Fprintf(out, "warning: %v\n", err)
	}
	if account != "" {
		return setupLinuxAs(cmd, account)
	}
	if _, err := setupControlPlaneApply(cmd, install.Options{Role: install.RoleControlPlane}); err != nil {
		return err
	}
	if err := verifyControlPlaneNomad(cmd.Context(), out); err != nil {
		return fmt.Errorf("the control plane isn't healthy yet: %w", err)
	}
	fmt.Fprintln(out, "\nHealth:")
	if _, err := setupHealth(cmd.Context(), out); err != nil {
		return fmt.Errorf("%w: `grove doctor` explains each one", err)
	}
	return nil
}

var setupControlPlaneApply = func(cmd *cobra.Command, opts install.Options) (install.RootOutcome, error) {
	return applyInstall(cmd, opts, false, setupYes, setupNoSudo, setupAdmin)
}

// controlPlaneInstalledHere reports whether this account already set up a control plane.
func controlPlaneInstalledHere() bool {
	if _, ok := install.LoadSetupState(install.Options{}, install.RoleControlPlane); ok {
		return true
	}
	// One installed by a grove from before the record: its config.yaml has the server's listen
	// address.
	cfg, _, err := config.Load()
	return err == nil && cfg.Server.Listen != ""
}

// setupLinuxAs runs `grove setup` as account, through sudo, with the environment systemctl --user
// needs to reach that account's (lingering) user manager. Its own run of setup finds it is that
// account and installs (or reconciles) the control plane there.
func setupLinuxAs(cmd *cobra.Command, account string) error {
	u, err := user.Lookup(account)
	if err != nil {
		return err
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	ctx, r := cmd.Context(), wizardRunner
	if err := r.RunAttached(ctx, "/usr/bin/sudo", "-u", account, "-H", "--", "/usr/bin/test", "-x", exe); err != nil {
		return fmt.Errorf("%s can't run %s (it lives in a home only you can read): install grove where every account can, such as /usr/local/bin, then run `grove setup` again", account, exe)
	}
	run := "/run/user/" + u.Uid
	fmt.Fprintf(cmd.OutOrStdout(), "\nRunning grove setup as %s:\n\n", account)
	return r.RunAttached(ctx, "/usr/bin/sudo", "-u", account, "-H", "--", "/usr/bin/env",
		"XDG_RUNTIME_DIR="+run, "DBUS_SESSION_BUS_ADDRESS=unix:path="+run+"/bus", exe, "setup")
}

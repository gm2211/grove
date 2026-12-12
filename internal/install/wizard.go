package install

// The first-run guide of `grove setup`: the things a machine needs before grove's own plan can
// run, that grove can check but only a person can finish (an Apple installer dialog, choosing or
// creating the account the worker runs as). Each one is a check first, like a plan step, so a
// re-run that finds it satisfied says [ok] and asks nothing. None of them ever sees or stores a
// login password: a new account's password is typed into sysadminctl's own prompt, never grove's.

import (
	"context"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
)

// XcodeAppPath is where a full Xcode lives, the one fleet's hostXcode shares.
const XcodeAppPath = "/Applications/Xcode.app"

// XcodeAppStoreURL opens Xcode's App Store page.
const XcodeAppStoreURL = "macappstore://apps.apple.com/app/id497799835"

// XcodeCLTInstalled reports whether the Command Line Tools (git, clang, what Homebrew needs) are
// installed: `xcode-select -p` names a developer directory that exists.
func XcodeCLTInstalled(ctx context.Context, r Runner) bool {
	out, _, err := r.Run(ctx, "/usr/bin/xcode-select", "-p")
	dir := strings.TrimSpace(out)
	if err != nil || dir == "" {
		return false
	}
	_, err = os.Stat(dir)
	return err == nil
}

// checkXcodeCLT is doctor's row for the Command Line Tools on a Mac.
func checkXcodeCLT(ctx context.Context, r Runner, opts Options) CheckResult {
	if XcodeCLTInstalled(ctx, r) {
		return CheckResult{Name: "xcode-clt", OK: true, Detail: "Command Line Tools installed"}
	}
	return CheckResult{
		Name: "xcode-clt", Detail: "the Command Line Tools are not installed (Homebrew, git and the worker's Tart install need them)",
		Person: true, Remediation: "run `xcode-select --install` and click Install in the dialog, or run `grove setup`, which waits for it",
		Run: setupRun(opts),
	}
}

// ValidAccountName is a name grove passes to sysadminctl, useradd, sudo -u and dscl.
func ValidAccountName(name string) error {
	if !adminAccountRE.MatchString(name) || name == "root" || len(name) > 32 {
		return fmt.Errorf("%q is not a usable account name (letters, digits, '.', '_' and '-'; not root)", name)
	}
	return nil
}

// StandardAccounts lists the accounts a person could run grove as that are not admins: on a Mac
// the users with a UniqueID of 501 or more that are not in the admin group, on Linux the users
// with a uid from 1000 to 60000 and a login shell. Sorted.
func StandardAccounts(ctx context.Context, r Runner, goos string) ([]string, error) {
	if goos == "darwin" {
		out, _, err := r.Run(ctx, "/usr/bin/dscl", ".", "-list", "/Users", "UniqueID")
		if err != nil {
			return nil, fmt.Errorf("list accounts: %w", err)
		}
		admins, err := AdminAccounts(ctx, r)
		if err != nil {
			return nil, err
		}
		isAdmin := map[string]bool{}
		for _, a := range admins {
			isAdmin[a] = true
		}
		var names []string
		for _, line := range strings.Split(out, "\n") {
			f := strings.Fields(line)
			if len(f) != 2 || strings.HasPrefix(f[0], "_") || isAdmin[f[0]] {
				continue
			}
			if uid, err := strconv.Atoi(f[1]); err == nil && uid >= 501 && ValidAccountName(f[0]) == nil {
				names = append(names, f[0])
			}
		}
		sort.Strings(names)
		return names, nil
	}
	out, _, err := r.Run(ctx, "/usr/bin/getent", "passwd")
	if err != nil {
		return nil, fmt.Errorf("list accounts: %w", err)
	}
	return parsePasswdAccounts(out), nil
}

func parsePasswdAccounts(passwd string) []string {
	var names []string
	for _, line := range strings.Split(passwd, "\n") {
		f := strings.Split(line, ":")
		if len(f) < 7 {
			continue
		}
		uid, err := strconv.Atoi(f[2])
		shell := f[6]
		if err != nil || uid < 1000 || uid > 60000 || strings.HasSuffix(shell, "nologin") || strings.HasSuffix(shell, "/false") {
			continue
		}
		if ValidAccountName(f[0]) == nil {
			names = append(names, f[0])
		}
	}
	sort.Strings(names)
	return names
}

// CreateAccountCommand is the command (run through sudo) that creates a standard account named
// name. On a Mac sysadminctl prompts for the new account's password itself ("-password -"), so the
// password goes from the keyboard to sysadminctl and grove never sees it. On Linux the account
// gets no password at all: grove runs as it through `sudo -u`, and nobody needs to log in as it.
func CreateAccountCommand(goos, name string) ([]string, error) {
	if err := ValidAccountName(name); err != nil {
		return nil, err
	}
	if goos == "darwin" {
		return []string{"/usr/sbin/sysadminctl", "-addUser", name, "-fullName", "Grove worker", "-password", "-"}, nil
	}
	return []string{"/usr/sbin/useradd", "--create-home", "--shell", "/bin/bash", "--comment", "Grove control plane", name}, nil
}

// LingerEnabled reports whether systemd keeps user's --user services running with nobody logged
// in (loginctl's Linger), which a control plane under systemd --user needs to start at boot.
func LingerEnabled(ctx context.Context, r Runner, user string) bool {
	out, _, err := r.Run(ctx, "loginctl", "show-user", user, "--property=Linger", "--value")
	return err == nil && strings.TrimSpace(out) == "yes"
}

// checkLinger is doctor's row for a Linux control plane: without linger, its systemd --user units
// stop when the account's last session ends and don't start at boot.
func checkLinger(ctx context.Context, r Runner, opts Options) CheckResult {
	u := os.Getenv("USER")
	if u == "" {
		return CheckResult{Name: "linger", OK: true, Warn: true, Detail: "can't tell which account this is ($USER unset)"}
	}
	if LingerEnabled(ctx, r, u) {
		return CheckResult{Name: "linger", OK: true, Detail: "systemd keeps " + u + "'s services running with nobody logged in"}
	}
	return CheckResult{
		Name: "linger", Detail: "systemd stops " + u + "'s grove services when the last session ends, and doesn't start them at boot",
		Person: true, Remediation: "run `sudo loginctl enable-linger " + u + "` (or `grove setup`, which offers it)",
		Run: setupRun(opts),
	}
}

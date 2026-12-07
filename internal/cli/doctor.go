package cli

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/gm2211/grove/internal/config"
	"github.com/gm2211/grove/internal/install"
)

// doctorTimeout bounds the checks, in addition to each individual HTTP check's own 3s budget,
// so a hung DNS lookup or similar can't make `grove doctor` hang forever. A fix has no such bound:
// it waits for a person typing a password.
const doctorTimeout = 20 * time.Second

var (
	doctorFixFlag    bool
	doctorWorkerUser string
)

var doctorCmd = &cobra.Command{
	Use:   "doctor",
	Short: "Check this machine's grove setup, and with --fix repair it: the one command for any problem",
	Long: `Checks this machine's grove setup: tailnet, services, firewall, Tart capacity.

With --fix (or answering yes when it asks), grove first updates itself to the latest verified
release, then repairs everything: as the worker user it re-runs the worker install, and when a
step needs root it asks for an admin's password once (su, then sudo) and does that part too.
Run as root (sudo grove doctor --fix), it does the root part for this Mac's worker user.`,
	Args: cobra.NoArgs,
	RunE: runDoctor,
}

func init() {
	doctorCmd.Flags().BoolVar(&doctorFixFlag, "fix", false, "repair what the checks find, asking for an admin's password if root is needed")
	doctorCmd.Flags().StringVar(&doctorWorkerUser, "worker-user", "", "")
	_ = doctorCmd.Flags().MarkHidden("worker-user")
	Root.AddCommand(doctorCmd)
}

// Seams for tests.
var (
	doctorEUID                   = os.Geteuid
	doctorRunner  install.Runner = install.ExecRunner{}
	doctorFix                    = fixDoctor
	doctorFixRoot                = fixDoctorAsRoot
)

func runDoctor(cmd *cobra.Command, _ []string) error {
	out := cmd.OutOrStdout()
	if doctorEUID() == 0 {
		if !doctorFixFlag {
			return errors.New("run grove doctor as the worker user; as root only `sudo grove doctor --fix` does anything")
		}
		return doctorFixRoot(cmd.Context(), out)
	}
	if doctorFixFlag {
		if err := doctorFix(cmd.Context(), cmd.InOrStdin(), out); err != nil {
			return err
		}
		fmt.Fprintln(out)
		return printDoctor(cmd.Context(), out)
	}
	err := printDoctor(cmd.Context(), out)
	if err == nil || !stdinIsTerminal() {
		if err != nil {
			fmt.Fprintln(out, "\n`grove doctor --fix` repairs these.")
		}
		return err
	}
	if !askYes(cmd.InOrStdin(), out, "\nFix it? [Y/n] ") {
		return err
	}
	if ferr := doctorFix(cmd.Context(), cmd.InOrStdin(), out); ferr != nil {
		return ferr
	}
	fmt.Fprintln(out)
	return printDoctor(cmd.Context(), out)
}

func printDoctor(ctx context.Context, out io.Writer) error {
	ctx, cancel := context.WithTimeout(ctx, doctorTimeout)
	defer cancel()

	cfg, _, err := config.Load()
	if err != nil && err != config.ErrNotFound {
		return err
	}

	results := install.RunDoctor(ctx, doctorRunner, install.Options{}, cfg)

	nameWidth := 0
	for _, r := range results {
		if len(r.Name) > nameWidth {
			nameWidth = len(r.Name)
		}
	}
	allOK := true
	for _, r := range results {
		mark := "✓"
		if r.OK && r.Warn {
			mark = "!"
		}
		if !r.OK {
			mark = "✗"
			allOK = false
		}
		fmt.Fprintf(out, "%s  %-*s  %s\n", mark, nameWidth, r.Name, r.Detail)
		if !r.OK && r.Remediation != "" {
			fmt.Fprintf(out, "   %-*s  -> %s\n", nameWidth, "", r.Remediation)
		}
	}
	if !allOK {
		return fmt.Errorf("one or more checks failed")
	}
	return nil
}

// askYes asks a [Y/n] question. A pressed Return is the default yes; an input that ends before
// any answer (EOF: an agent's or script's shell whose stdin looks like a terminal but has nobody
// behind it) is no, so `grove doctor` never runs its fixes on a question nobody answered.
func askYes(in io.Reader, out io.Writer, prompt string) bool {
	fmt.Fprint(out, prompt)
	line, err := bufio.NewReader(in).ReadString('\n')
	if err != nil && strings.TrimSpace(line) == "" {
		fmt.Fprintln(out)
		return false
	}
	a := strings.ToLower(strings.TrimSpace(line))
	return a == "" || a == "y" || a == "yes"
}

// doctorUpdatedEnv marks a doctor --fix that already updated grove and re-ran itself.
const doctorUpdatedEnv = "GROVE_DOCTOR_UPDATED"

// updateBeforeFix installs a newer verified release over this binary, if there is one, and runs
// the new binary's doctor --fix in this process's place, so the fixes are the latest grove's. Any
// failure to update is reported and the fix goes on with this grove.
func updateBeforeFix(ctx context.Context, out io.Writer) {
	if os.Getenv(doctorUpdatedEnv) != "" || !install.NewerVersion("v999999.0.0", Version) {
		return // already updated, or a development build
	}
	u, err := newUpdater()
	if err != nil || install.SelfUpdatable(u.exe) != nil {
		return
	}
	latest, err := install.LatestGroveRelease(ctx, u.runner)
	if err != nil {
		fmt.Fprintf(out, "Couldn't check for a newer grove (%v); fixing with this one.\n", err)
		return
	}
	if !install.NewerVersion(latest, u.diskVersion(ctx)) {
		return
	}
	fmt.Fprintf(out, "Updating grove to %s first.\n", strings.TrimPrefix(latest, "v"))
	if err := u.update(ctx, latest, out); err != nil {
		fmt.Fprintf(out, "Couldn't update grove (%v); fixing with this one.\n", err)
		return
	}
	env := append(os.Environ(), doctorUpdatedEnv+"=1")
	err = syscall.Exec(u.exe, []string{u.exe, "doctor", "--fix"}, env)
	fmt.Fprintf(out, "Couldn't start the updated grove (%v); fixing with this one.\n", err)
}

// fixDoctor is `grove doctor --fix` for an ordinary account.
func fixDoctor(ctx context.Context, in io.Reader, out io.Writer) error {
	updateBeforeFix(ctx, out)
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	r := doctorRunner
	admin := isAdmin(ctx, r)
	if !install.WorkerInstalledHere(install.Options{}) {
		if !admin {
			return errors.New("this account has no grove worker and isn't an admin: run `grove doctor --fix` as the worker's account")
		}
		fmt.Fprintln(out, "No worker runs as this account; doing the root part for this Mac's worker through sudo.")
		return r.RunAttached(ctx, "/usr/bin/sudo", exe, "doctor", "--fix")
	}

	fmt.Fprintln(out, "Re-running this account's worker install.")
	args := []string{"install", "--role", "worker"}
	if !admin {
		args = append(args, "--no-sudo", "--admin-hint", "grove doctor --fix does them next, with an admin's password.")
	}
	ierr := r.RunAttached(ctx, exe, args...)
	if admin {
		return ierr // an admin's install ran its root steps through sudo itself
	}
	need, err := install.RootNeeded(ctx, r)
	if err != nil {
		return errors.Join(ierr, err)
	}
	if len(need) == 0 {
		return ierr
	}
	if !stdinIsTerminal() {
		return fmt.Errorf("%s need root: run `grove doctor --fix` on a terminal, where it asks for an admin's password", strings.Join(need, ", "))
	}
	who, err := chooseAdmin(ctx, r, in, out)
	if err != nil {
		return err
	}
	// The install's error is most likely the root steps it left for this; the checks that follow
	// show anything else.
	return install.EscalateAsAdmin(ctx, r, Version, who, out)
}

// fixDoctorAsRoot is `sudo grove doctor --fix`.
func fixDoctorAsRoot(ctx context.Context, out io.Writer) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	return install.FixAsRoot(ctx, doctorRunner, exe, Version, doctorWorkerUser, out)
}

func isAdmin(ctx context.Context, r install.Runner) bool {
	groups, _, err := r.Run(ctx, "/usr/bin/id", "-Gn")
	if err != nil {
		return false
	}
	for _, g := range strings.Fields(groups) {
		if g == "admin" {
			return true
		}
	}
	return false
}

func chooseAdmin(ctx context.Context, r install.Runner, in io.Reader, out io.Writer) (string, error) {
	admins, err := install.AdminAccounts(ctx, r)
	if err != nil {
		return "", err
	}
	switch len(admins) {
	case 0:
		return "", errors.New("this Mac has no admin account to do the root part")
	case 1:
		return admins[0], nil
	}
	fmt.Fprintf(out, "Which admin account? (%s) ", strings.Join(admins, ", "))
	line, _ := bufio.NewReader(in).ReadString('\n')
	pick := strings.TrimSpace(line)
	for _, a := range admins {
		if a == pick {
			return a, nil
		}
	}
	return "", fmt.Errorf("%q is not one of this Mac's admin accounts", pick)
}

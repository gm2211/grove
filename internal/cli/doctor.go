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
	"github.com/gm2211/grove/internal/tui"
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
step needs root and this Mac has no root helper yet, it asks for an admin's password once (su, then
sudo), installs the helper, and never asks again: with the helper, the worker daemons, keep-awake
and the VM firewall are done by the helper, no admin.
Run as root (sudo grove doctor --fix), it installs or updates the helper for this Mac's worker
user and does the rest of the root part.`,
	Args: cobra.NoArgs,
	RunE: runDoctor,
}

func init() {
	doctorCmd.Flags().BoolVar(&doctorFixFlag, "fix", false, "repair what the checks find (an admin's password is asked for once, to install the root helper, if this Mac has none)")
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
	in := bufio.NewReader(cmd.InOrStdin())
	pr := doctorPrompts(in, out)
	if doctorFixFlag {
		if err := doctorFix(cmd.Context(), in, out); err != nil {
			return err
		}
		fmt.Fprintln(out)
		results, err := printDoctor(cmd.Context(), out)
		if _, person := splitFailures(results); err != nil && len(person) > 0 && stdinIsTerminal() {
			return walkThrough(cmd.Context(), pr, person)
		}
		return err
	}
	results, err := printDoctor(cmd.Context(), out)
	if err == nil {
		return nil
	}
	auto, person := splitFailures(results)
	if !stdinIsTerminal() {
		if len(auto) > 0 {
			fmt.Fprintf(out, "\n`grove doctor --fix` repairs %s.\n", failureNames(auto))
		}
		if len(person) > 0 {
			fmt.Fprintf(out, "%s %s you: run `grove doctor` at a terminal and it walks you through, one step at a time.\n",
				capitalize(failureNames(person)), needVerb(len(person)))
		}
		return err
	}
	if len(auto) > 0 {
		fmt.Fprintln(out)
		if yes, aerr := pr.Confirm(fmt.Sprintf("grove can fix %s by itself. Fix now?", failureNames(auto)), true); aerr != nil || !yes {
			return err
		}
		if ferr := doctorFix(cmd.Context(), in, out); ferr != nil {
			return ferr
		}
		fmt.Fprintln(out)
		if results, err = printDoctor(cmd.Context(), out); err == nil {
			return nil
		}
		_, person = splitFailures(results)
	}
	if len(person) == 0 {
		return err
	}
	return walkThrough(cmd.Context(), pr, person)
}

// doctorPrompts builds the prompter (a seam: tests force plain prompts). in is the one buffered
// stdin every prompt shares.
var doctorPrompts = func(in *bufio.Reader, out io.Writer) *tui.Prompter {
	pr := tui.Prompts(os.Stdin, out)
	if !pr.Styled {
		pr.In = in
	}
	return pr
}

// splitFailures sorts the failed checks into those `grove doctor --fix` repairs by itself and
// those that need the person.
func splitFailures(results []install.CheckResult) (auto, person []install.CheckResult) {
	for _, r := range results {
		switch {
		case r.OK:
		case r.Person:
			person = append(person, r)
		default:
			auto = append(auto, r)
		}
	}
	return auto, person
}

func failureNames(rs []install.CheckResult) string {
	names := make([]string, len(rs))
	for i, r := range rs {
		names[i] = r.Name
	}
	switch len(names) {
	case 1:
		return names[0]
	case 2:
		return names[0] + " and " + names[1]
	}
	return strings.Join(names[:len(names)-1], ", ") + " and " + names[len(names)-1]
}

func needVerb(n int) string {
	if n == 1 {
		return "needs"
	}
	return "need"
}

func capitalize(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

// doctorChecks runs every check against this machine's config. A seam for tests.
var doctorChecks = func(ctx context.Context) ([]install.CheckResult, error) {
	ctx, cancel := context.WithTimeout(ctx, doctorTimeout)
	defer cancel()
	cfg, _, err := config.Load()
	if err != nil && err != config.ErrNotFound {
		return nil, err
	}
	results := install.RunDoctor(ctx, doctorRunner, install.Options{}, cfg)
	if cfg != nil && len(cfg.MigratedKeys()) > 0 {
		results = append(results, install.CheckResult{Name: "inline-credentials", OK: true, Warn: true, Detail: "Moved inline credentials from config.yaml to protected files: " + strings.Join(cfg.MigratedKeys(), ", ")})
	}
	return results, nil
}

func printDoctor(ctx context.Context, out io.Writer) ([]install.CheckResult, error) {
	results, err := doctorChecks(ctx)
	if err != nil {
		return nil, err
	}

	nameWidth := 0
	for _, r := range results {
		if len(r.Name) > nameWidth {
			nameWidth = len(r.Name)
		}
	}
	p := tui.For(out)
	allOK := true
	for _, r := range results {
		if !r.OK {
			allOK = false
		}
		name := fmt.Sprintf("%-*s", nameWidth, r.Name)
		detail := r.Detail
		if r.OK && !r.Warn {
			detail = p.Muted(detail)
		} else if !r.OK {
			name = p.Color(tui.ToneBad, name)
		}
		fmt.Fprintf(out, "%s  %s  %s\n", p.Mark(r.OK, r.Warn), name, detail)
		if !r.OK && r.Remediation != "" && !stdinIsTerminal() {
			fmt.Fprintf(out, "   %-*s  %s\n", nameWidth, "", p.Muted("-> "+r.Remediation))
		}
	}
	if !allOK {
		return results, fmt.Errorf("one or more checks failed")
	}
	return results, nil
}

// doctorUpdatedEnv marks a doctor --fix that already updated grove and re-ran itself.
const doctorUpdatedEnv = "GROVE_DOCTOR_UPDATED"

// updateBeforeFix installs a newer verified release over this binary, if there is one, and runs
// the new binary's doctor --fix in this process's place, so the fixes are the latest grove's. Any
// failure to update is reported and the fix goes on with this grove.
func updateBeforeFix(ctx context.Context, out io.Writer) {
	updateThenReexec(ctx, out, []string{"doctor", "--fix"}, "fixing")
}

// updateThenReexec installs a newer verified release over this binary, if there is one, and runs
// args with the new binary in this process's place (doing names what goes on with this grove when
// it can't). It never returns once the new binary runs.
func updateThenReexec(ctx context.Context, out io.Writer, args []string, doing string) {
	if os.Getenv(doctorUpdatedEnv) != "" || !install.NewerVersion("v999999.0.0", Version) {
		return // already updated, or a development build
	}
	u, err := newUpdater()
	if err != nil || install.SelfUpdatable(u.exe) != nil {
		return
	}
	latest, err := install.LatestGroveRelease(ctx, u.runner)
	if err != nil {
		fmt.Fprintf(out, "Couldn't check for a newer grove (%v); %s with this one.\n", err, doing)
		return
	}
	if !install.NewerVersion(latest, u.diskVersion(ctx)) {
		return
	}
	fmt.Fprintf(out, "Updating grove to %s first.\n", strings.TrimPrefix(latest, "v"))
	if err := u.update(ctx, latest, out); err != nil {
		fmt.Fprintf(out, "Couldn't update grove (%v); %s with this one.\n", err, doing)
		return
	}
	env := append(os.Environ(), doctorUpdatedEnv+"=1")
	err = syscall.Exec(u.exe, append([]string{u.exe}, args...), env)
	fmt.Fprintf(out, "Couldn't start the updated grove (%v); %s with this one.\n", err, doing)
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
	fmt.Fprintln(out, "This Mac's root helper is missing or too old. One admin password now installs it, and grove never asks for an admin again for the worker daemons, keep-awake or the VM firewall.")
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
	pick := readLine(in)
	for _, a := range admins {
		if a == pick {
			return a, nil
		}
	}
	return "", fmt.Errorf("%q is not one of this Mac's admin accounts", pick)
}

// readLine reads one line, trimmed. A *bufio.Reader is read in place, so prompts in a row share
// what it buffered; anything else is read a byte at a time, so nothing past the line is lost.
func readLine(in io.Reader) string {
	if br, ok := in.(*bufio.Reader); ok {
		line, _ := br.ReadString('\n')
		return strings.TrimSpace(line)
	}
	var b strings.Builder
	buf := make([]byte, 1)
	for {
		n, err := in.Read(buf)
		if n > 0 {
			if buf[0] == '\n' {
				break
			}
			b.WriteByte(buf[0])
		}
		if err != nil {
			break
		}
	}
	return strings.TrimSpace(b.String())
}

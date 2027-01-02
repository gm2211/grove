package cli

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"strings"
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
	Long: `Checks this machine's grove setup: tailnet, services, firewall, Tart capacity, and whether a
newer grove release is out. When a newer grove is all it finds, it asks to update (the same
verified update as ` + "`grove update`" + `, or ` + "`brew upgrade`" + ` for a Homebrew grove this account owns).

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
	doctorEUID                        = os.Geteuid
	doctorRunner       install.Runner = install.ExecRunner{}
	doctorFix                         = fixDoctor
	doctorFixRoot                     = fixDoctorAsRoot
	doctorGroveVersion                = groveVersionResult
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
		question := fmt.Sprintf("grove can fix %s by itself. Fix now?", failureNames(auto))
		fix := doctorFix
		if next, ok := onlyUpdate(auto); ok {
			// Only a newer grove: update, nothing else re-installed.
			question = fmt.Sprintf("grove %s is out. Update now?", next)
			fix = func(ctx context.Context, _ io.Reader, out io.Writer) error { return doctorUpdateOnly(ctx, out) }
		}
		if yes, aerr := pr.Confirm(question, true); aerr != nil || !yes {
			return err
		}
		if ferr := fix(cmd.Context(), in, out); ferr != nil {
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
	if r := doctorGroveVersion(ctx); r != nil {
		results = append(results, *r)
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

// fixDoctor is `grove doctor --fix` for an ordinary account.
func fixDoctor(ctx context.Context, in io.Reader, out io.Writer) error {
	updateBeforeFix(ctx, out)
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	r := doctorRunner
	if runtime.GOOS == "darwin" {
		// Tap trust is this account's own, whichever account the worker runs as.
		if err := install.TrustInstalledTaps(ctx, r, out); err != nil {
			fmt.Fprintf(out, "%v\n", err)
		}
	}
	admin := isAdmin(ctx, r)
	if !install.WorkerInstalledHere(install.Options{}) {
		if !admin {
			return errors.New("this account has no grove worker and isn't an admin: run `grove doctor --fix` as the worker's account")
		}
		if owner := install.OtherUsersWorker(install.Options{}); owner != "" {
			// That account's worker, repaired as it: its own steps as it, the root steps through
			// one sudo, no new join.
			fmt.Fprintf(out, "This Mac's worker runs as %s; checking and repairing it as %s.\n", owner, owner)
			return r.RunAttached(ctx, exe, "setup", "--user", owner)
		}
		fmt.Fprintln(out, "No worker runs as this account; doing the root part for this Mac's worker through sudo.")
		return r.RunAttached(ctx, "/usr/bin/sudo", exe, "doctor", "--fix")
	}

	// This account's worker (on the control plane's own Mac too): re-run its install, then see
	// that its VMs are Nomad nodes, repairing the relay and having stuck VMs rebuilt if not.
	err = fixWorkerInstall(ctx, in, out, r, exe, admin)
	if rerr := repairNomadJoin(ctx, out); rerr != nil {
		err = errors.Join(err, rerr)
	} else if perr := runNomadProbe(ctx, out); perr != nil {
		// Joined, but a test job on a VM failed: say which.
		err = errors.Join(err, perr)
	}
	// Last, and whatever the Nomad part found: the control plane's `tailscale ssh` to this Mac. A
	// failure adds to the error; it never repairs or hides anything above.
	return withTailscaleSSH(ctx, out, err)
}

func fixWorkerInstall(ctx context.Context, in io.Reader, out io.Writer, r install.Runner, exe string, admin bool) error {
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
	if install.RootHelperWantedForTailscale(ctx, r, install.Options{}) {
		// Updating this Mac's Tailscale from the control plane is the root helper's (version 3).
		need = append(need, "root-helper (Tailscale updates)")
	}
	if signer, err := install.SignerNeedsRoot(install.Options{}); err != nil {
		fmt.Fprintf(out, "The signer: %v\n", err)
	} else if signer {
		need = append(need, "the signer")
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
	// The signer is set up whatever the worker's own root steps came to.
	ask := func(question string) (bool, error) {
		return doctorPrompts(bufio.NewReader(os.Stdin), out).Confirm(question, false)
	}
	return errors.Join(
		install.FixAsRoot(ctx, doctorRunner, exe, Version, doctorWorkerUser, out),
		install.FixSignerAsRoot(ctx, doctorRunner, exe, doctorWorkerUser, ask, out),
	)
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

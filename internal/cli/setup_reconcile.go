package cli

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/gm2211/grove/internal/config"
	"github.com/gm2211/grove/internal/install"
)

// Seams for tests.
var (
	// setupUpdate brings grove to the latest verified release and re-runs setup with it, so the
	// steps a re-run reconciles to are the newest grove's.
	setupUpdate = func(ctx context.Context, out io.Writer) {
		updateThenReexec(ctx, out, append([]string{}, os.Args[1:]...), "reconciling")
	}
	setupReconcileApply = func(cmd *cobra.Command, opts install.Options) (install.RootOutcome, error) {
		opts = withControlPlaneBrokerToken(cmd.Context(), opts, false, cmd.ErrOrStderr())
		return applyInstall(cmd, opts, false, setupYes, setupNoSudo, setupAdmin)
	}
	setupHealth = printDoctor
)

// reconcileSetup is `grove setup` on a Mac whose worker is already installed for this account.
// Joining again would mean a new approval and new credentials for a worker that has working ones,
// so it reconciles instead, like `grove doctor --fix`: every step of the worker plan is checked
// against what this grove renders, and only those that differ are applied (a step a newer grove
// added is one that differs). Steps that need root go the way setup's always did. It ends with the
// doctor's checks, so a re-run says plainly whether the Mac is healthy now.
func reconcileSetup(cmd *cobra.Command) error {
	out := cmd.OutOrStdout()
	current := ""
	if cfg, _, err := config.Load(); err == nil {
		current = strings.TrimRight(cfg.Server.URL, "/")
	}
	if s := strings.TrimRight(setupServer, "/"); s != "" && current != "" && s != current {
		return fmt.Errorf("this Mac's worker is already joined to %s; pass --rejoin to join %s instead", current, s)
	}
	fmt.Fprintf(out, "This Mac is already set up: worker %q, control plane %s.\n"+
		"Reconciling: checking every setup step and changing only what differs. Nothing is joined again (--rejoin starts over).\n\n",
		orUnknown(install.InstalledWorkerName(install.Options{})), orUnknown(current))
	setupUpdate(cmd.Context(), out)

	opts := install.Options{
		Role: install.RoleWorker, RegistryUser: setupRegistryUser, RegistryToken: os.Getenv("GROVE_REGISTRY_TOKEN"),
	}
	opts.Rootless, opts.NoAutoRootless = rootlessFlag(cmd, setupRootless)
	outcome, err := setupReconcileApply(cmd, opts)
	if err != nil {
		return fmt.Errorf("%w; `grove setup --rejoin` starts over with a fresh join", err)
	}
	if outcome == install.RootPrinted {
		return errors.New("the root steps are not done yet: an admin must run the block printed above, then run `grove setup` again to finish")
	}
	fmt.Fprintln(out, "\nHealth after reconciling:")
	results, err := setupHealth(cmd.Context(), out)
	if err == nil {
		fmt.Fprintln(out, "\nThis Mac matches this grove's setup and every check passes.")
		return nil
	}
	if _, person := splitFailures(results); len(person) > 0 && stdinIsTerminal() {
		return walkThrough(cmd.Context(), doctorPrompts(bufio.NewReader(cmd.InOrStdin()), out), person)
	}
	return fmt.Errorf("%w: `grove doctor` explains each one", err)
}

package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/spf13/cobra"

	"github.com/gm2211/grove/internal/install"
)

var workerVerifyTimeout time.Duration
var workerVerifyNoTestJob bool

var workerVerifyCmd = &cobra.Command{
	Use:   "verify",
	Short: "Wait until this Mac's VMs are Nomad nodes, repairing them once if they never join.",
	Long: `Wait until every VM on this Mac is a ready Nomad node, so it takes jobs.

It reads what the control plane tells this Mac's broker. If VMs have run for a while without
joining Nomad it runs the same repair as ` + "`grove doctor --fix`" + ` once (checks the broker's Nomad
relay and this Mac's route to the control plane, then asks the control plane to rebuild the stuck
VMs once they are idle) and keeps waiting. It exits non-zero, naming the VMs, when they are still
not nodes after --timeout. A Mac that has no VMs after 5 minutes only gets a warning.

Once every VM is a node, the control plane runs a one-line test job on each VM (a probe job pinned
to that VM's node, then removed) to prove it takes jobs; if one fails it repairs once and tries
again. --no-test-job skips that.

After that, whatever it found, the control plane proves it can ` + "`tailscale ssh`" + ` to this Mac (how a
Mac with no Remote Login is repaired remotely): one line, and a non-zero exit with the one action
when it can't. An older control plane that doesn't answer only gets a warning.`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		return verifyWorkerNomad(cmd.Context(), cmd.OutOrStdout(), workerVerifyTimeout, workerVerifyNoTestJob)
	},
}

func init() {
	workerVerifyCmd.Flags().DurationVar(&workerVerifyTimeout, "timeout", 20*time.Minute, "how long to wait for every VM to be a Nomad node")
	workerVerifyCmd.Flags().BoolVar(&workerVerifyNoTestJob, "no-test-job", false, "don't run the control plane's test job on each VM once they are nodes")
	workerCmd.AddCommand(workerVerifyCmd)
}

// verifyWorkerNomad is a seam for tests.
var verifyWorkerNomad = func(ctx context.Context, out io.Writer, timeout time.Duration, noTestJob bool) error {
	err := install.VerifyWorkerNomad(ctx, doctorRunner, install.Options{}, out, timeout, install.JoinWait{Version: Version, SkipProbe: noTestJob})
	return withTailscaleSSH(ctx, out, err)
}

// withTailscaleSSH runs the Tailscale SSH proof after the Nomad part, whatever that found: its
// result (nomadErr) stays, and a Tailscale SSH failure adds to it without triggering any repair
// (never RepairNomadJoin: Nomad has nothing to do with it).
func withTailscaleSSH(ctx context.Context, out io.Writer, nomadErr error) error {
	if serr := verifyTailscaleSSH(ctx, out); serr != nil {
		return errors.Join(nomadErr, serr)
	}
	return nomadErr
}

// verifyTailscaleSSH proves the control plane can `tailscale ssh` to this Mac (see
// install.VerifyTailscaleSSH). A seam for tests.
var verifyTailscaleSSH = func(ctx context.Context, out io.Writer) error {
	return install.VerifyTailscaleSSH(ctx, install.Options{}, out, install.JoinWait{Version: Version})
}

// runNomadProbe is what `grove doctor --fix` calls once the repair succeeded: the control plane's
// test job on each of this Mac's VMs. A seam for tests.
var runNomadProbe = func(ctx context.Context, out io.Writer) error {
	return install.RunNomadProbe(ctx, install.Options{}, out, install.JoinWait{Version: Version})
}

// repairNomadJoin is what `grove doctor --fix` calls once the worker install is done; a seam for
// tests.
var repairNomadJoin = func(ctx context.Context, out io.Writer) error {
	return install.RepairNomadJoin(ctx, doctorRunner, install.Options{}, out, install.JoinWait{Version: Version})
}

// setupVerifyNomad is what `grove setup` runs once a worker is online: wait until its VMs are
// Nomad nodes. asUser "" verifies this account's worker in process; otherwise it runs
// `sudo -n -u <user> -H -- <groveBin> worker verify` in the admin's sudo session. A seam for tests.
var setupVerifyNomad = setupVerifyNomadImpl

func setupVerifyNomadImpl(ctx context.Context, r install.Runner, out io.Writer, asUser, groveBin string) error {
	if asUser == "" {
		return verifyWorkerNomad(ctx, out, workerVerifyTimeout20m, false)
	}
	fmt.Fprintf(out, "\nVerifying %s's VMs join Nomad:\n", asUser)
	return r.RunStreaming(ctx, "", "/usr/bin/sudo", "-n", "-u", asUser, "-H", "--", groveBin, "worker", "verify")
}

const workerVerifyTimeout20m = 20 * time.Minute

package cli

import (
	"context"
	"fmt"
	"io"
	"time"

	"github.com/gm2211/grove/internal/install"
)

// How long setup keeps looking for the control plane when the first pass finds none. A Mac that
// has only just signed in to Tailscale sees its peers some seconds (or, behind device approval,
// minutes) later: the first pass found nothing, and setup told the operator to create a control
// plane while theirs was there, one rerun away. A second control plane would clash with it.
var (
	groveDiscoveryWait = 2 * time.Minute
	groveDiscoveryPoll = 5 * time.Second
)

// defaultTailscaleRefresh re-reads `tailscale status`, so each discovery pass sees peers that came
// into view since the last one.
func defaultTailscaleRefresh(r install.Runner) func(context.Context) (*install.TailscaleStatus, error) {
	return func(ctx context.Context) (*install.TailscaleStatus, error) {
		bin, err := install.FindTailscale(nil, nil)
		if err != nil {
			return nil, err
		}
		return install.GetTailscaleStatus(ctx, r, bin)
	}
}

// discoverGroveWaiting runs discoverGrove and, while it finds nothing, re-reads the tailnet and
// tries again every poll until wait passes. It returns what it found and the last status read.
func discoverGroveWaiting(ctx context.Context, st *install.TailscaleStatus, refresh func(context.Context) (*install.TailscaleStatus, error),
	probe func(context.Context, string) bool, out io.Writer, wait, poll time.Duration) ([]groveCandidate, *install.TailscaleStatus) {
	deadline := time.Now().Add(wait)
	said := false
	for {
		if found := discoverGrove(ctx, st, probe); len(found) > 0 {
			return found, st
		}
		if time.Now().Add(poll).After(deadline) || ctx.Err() != nil {
			return nil, st
		}
		if !said {
			fmt.Fprintf(out, "Looking for the Grove control plane on your tailnet (this Mac sees %d other online device(s) so far; waiting up to %s)...\n", len(st.TailnetPeers()), wait)
			said = true
		}
		if sleepCtx(ctx, poll) != nil {
			return nil, st
		}
		if fresh, err := refresh(ctx); err == nil && fresh.BackendState == "Running" {
			st = fresh
		}
	}
}

// noGroveFound explains an empty discovery without ever suggesting a new control plane: from
// here setup can't tell "there is none" from "this Mac can't reach it yet", and a second control
// plane would clash with an existing one. Creating the first is `grove install --role
// control-plane`, documented in docs/INSTALL.md, not something to nudge a joining Mac towards.
func noGroveFound(st *install.TailscaleStatus) error {
	peers := len(st.TailnetPeers())
	if peers == 0 {
		return fmt.Errorf("this Mac can't see any other device on your tailnet yet, so it can't reach the Grove control plane. " +
			"If your tailnet requires device approval, approve this Mac at https://login.tailscale.com/admin/machines; " +
			"check that your access controls let it see the control plane, then run `grove setup` again " +
			"(or `grove setup --server http://<control-plane>:6130`)")
	}
	return fmt.Errorf("this Mac sees %d other device(s) on your tailnet, but none answered as Grove on port 6130. "+
		"Check that the control plane is on and running `grove serve`, and that your tailnet's access controls let this Mac reach it on port 6130, "+
		"then run `grove setup` again, or name it with `grove setup --server http://<control-plane>:6130`", peers)
}

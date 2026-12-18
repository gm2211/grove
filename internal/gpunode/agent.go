package gpunode

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"github.com/gm2211/grove/internal/compute"
	"github.com/gm2211/grove/internal/server"
)

// Poller is the node's broker poll (apiclient.Client.GPUNodePoll).
type Poller interface {
	GPUNodePoll(ctx context.Context, gpus []compute.GPU, report *server.GroveReport, wantIdentity bool) (*server.BrokerEntriesResponse, error)
}

// Agent keeps a GPU node's Nomad client enrolled: each Tick it reports its GPU, and asks for a new
// identity when it has none, when its certificate is within RenewBefore of its end, or while it is
// not registered (at most every AskUnregistered, since each ask mints an introduction token).
type Agent struct {
	Poll   Poller
	Run    Runner
	Paths  Paths
	Detect func(ctx context.Context) ([]compute.GPU, error)
	// Report and Update connect grove's self-update (cli selfUpdateState); either may be nil.
	Report func() server.GroveReport
	Update func()
	// Turn hears the control plane's word on this node's turn to update (server.GroveRollout).
	Turn func(rollout string)
	Now  func() time.Time
	Log  *slog.Logger

	lastAsk    time.Time
	registered bool
}

// AskUnregistered is how often an unregistered node asks for a fresh introduction token (each
// lives 30 minutes).
const AskUnregistered = 10 * time.Minute

// Interval is how often Run ticks.
const Interval = 30 * time.Second

func (a *Agent) now() time.Time {
	if a.Now != nil {
		return a.Now()
	}
	return time.Now()
}

func (a *Agent) log() *slog.Logger {
	if a.Log != nil {
		return a.Log
	}
	return slog.Default()
}

// needIdentity says whether this tick asks for an identity.
func (a *Agent) needIdentity(now time.Time) bool {
	for _, f := range []string{"ca.pem", "node.pem", "node-key.pem"} {
		if _, err := os.Stat(filepath.Join(a.Paths.TLSDir(), f)); err != nil {
			return a.lastAsk.IsZero() || now.Sub(a.lastAsk) >= time.Minute
		}
	}
	if _, err := os.Stat(a.Paths.NodeConfig()); err != nil {
		return a.lastAsk.IsZero() || now.Sub(a.lastAsk) >= time.Minute
	}
	if end := CertNotAfter(a.Paths); end.IsZero() || end.Sub(now) < RenewBefore {
		return a.lastAsk.IsZero() || now.Sub(a.lastAsk) >= time.Minute
	}
	return !a.registered && (a.lastAsk.IsZero() || now.Sub(a.lastAsk) >= AskUnregistered)
}

// Tick runs one poll.
func (a *Agent) Tick(ctx context.Context) error {
	log := a.log()
	var gpus []compute.GPU
	if a.Detect != nil {
		if g, err := a.Detect(ctx); err == nil {
			gpus = g
		} else {
			log.Warn("gpu node: cannot read the GPU; reporting none", "err", err)
		}
	}
	var report *server.GroveReport
	if a.Report != nil {
		r := a.Report()
		report = &r
	}
	now := a.now()
	ask := a.needIdentity(now)
	if ask {
		a.lastAsk = now
	}
	resp, err := a.Poll.GPUNodePoll(ctx, gpus, report, ask)
	if err != nil {
		return err
	}
	if a.Turn != nil {
		a.Turn(resp.GroveRollout)
	}
	if resp.UpdateGrove && a.Update != nil {
		a.Update()
	}
	if st := resp.GPUNode; st != nil {
		a.registered = st.Registered
		if st.Error != "" {
			log.Warn("gpu node: the control plane says", "err", st.Error)
		}
	}
	if resp.NomadNode == nil {
		return nil
	}
	applied, err := Apply(a.Paths, resp.NomadNode, now)
	if err != nil {
		log.Error("gpu node: refused the identity the control plane sent", "err", err)
		return err
	}
	log.Info("gpu node: Nomad identity written", "identity", resp.NomadNode.String(), "config", applied.Config, "cert", applied.Cert, "intro", applied.Intro)
	return Reload(ctx, a.Run, applied)
}

// RunLoop ticks every Interval until ctx ends.
func (a *Agent) RunLoop(ctx context.Context) {
	for {
		if err := a.Tick(ctx); err != nil && ctx.Err() == nil {
			a.log().Warn("gpu node: poll failed", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(Interval):
		}
	}
}

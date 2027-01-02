package cli

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/gm2211/grove/internal/dispatch"
	"github.com/gm2211/grove/internal/install"
	"github.com/gm2211/grove/internal/orchard"
)

const (
	// controllerHealInterval is how often `grove serve` looks whether the Orchard controller
	// drifted from the unit grove renders; controllerHealFirst is the first look after start.
	controllerHealInterval = 30 * time.Minute
	controllerHealFirst    = 5 * time.Minute
	// controllerHealBusy is when it looks again after finding a job running. On a busy fleet a
	// look every half hour could keep landing on a job and never reload.
	controllerHealBusy = time.Minute
	// controllerHealPatience is how long it waits for a moment with no job at all. After that it
	// reloads while jobs run, as long as none of them reaches its VM through Orchard.
	controllerHealPatience = 30 * time.Minute
	// controllerRestartBackoff spaces reloads: one that didn't clear the drift is not repeated
	// every half hour.
	controllerRestartBackoff = 24 * time.Hour
)

// controllerBusy says what a reload of the Orchard controller would disturb.
type controllerBusy int

const (
	controllerIdle  controllerBusy = iota
	controllerJobs                 // jobs run, all through Nomad: a reload only pauses scheduling for seconds
	controllerInUse                // a job reaches its VM through Orchard, or grove can't tell
)

// controllerUse sorts the jobs that are pending or running. Only an isolated pool's job (sealed or
// private) talks to its VM through the controller; a pool this process doesn't know counts as one.
func controllerUse(jobs []dispatch.Job, pools []dispatch.PoolConfig) controllerBusy {
	shared := map[string]bool{}
	for _, p := range pools {
		shared[p.Name] = !p.Isolated
	}
	use := controllerIdle
	for _, j := range jobs {
		if j.Status != dispatch.StatusPending && j.Status != dispatch.StatusRunning {
			continue
		}
		if !shared[j.Request.Pool] || (j.Fallback != nil && !shared[j.Fallback.To]) {
			return controllerInUse
		}
		use = controllerJobs
	}
	return use
}

// controllerHealGate decides whether a look may reload the controller now.
type controllerHealGate struct {
	busySince time.Time // when the current run of busy looks began; zero: the last look wasn't busy
}

func (g *controllerHealGate) mayAct(use controllerBusy, now time.Time) bool {
	if use == controllerIdle {
		g.busySince = time.Time{}
		return true
	}
	if g.busySince.IsZero() {
		g.busySince = now
	}
	if use == controllerJobs && now.Sub(g.busySince) >= controllerHealPatience {
		g.busySince = time.Time{}
		return true
	}
	return false
}

// runControllerHeal keeps this control plane's Orchard controller on the rendered LaunchAgent
// (install.HealOrchardController), when controllerHealGate says nothing would be disturbed.
func runControllerHeal(ctx context.Context, cfgDir string, oc orchard.Client, use func(context.Context) controllerBusy) {
	var lastRestart time.Time
	var gate controllerHealGate
	reachable := func(ctx context.Context) error {
		ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		_, err := oc.ListWorkers(ctx)
		return err
	}
	var clientTried bool
	controllerHealLoop(ctx, time.After, func() (busy bool) {
		u := use(ctx)
		// The control plane's own Nomad client runs only the jobs that count as controllerInUse. One
		// try per start: a client that came up unhealthy got its old config back.
		if !clientTried && u != controllerInUse {
			clientTried = true
			changed, err := install.HealNomadSandboxClient(ctx, install.ExecRunner{}, install.Options{GroveVersion: Version}, cfgDir, nomadSandboxClientHealthy)
			if err != nil {
				slog.Warn("serve: could not make the control plane's Nomad client keep finished jobs' logs", "err", err)
			} else if changed {
				slog.Info("serve: the control plane's Nomad client now keeps finished jobs' logs whatever the disk use")
			}
		}
		if !lastRestart.IsZero() && time.Since(lastRestart) < controllerRestartBackoff {
			return false
		}
		if !gate.mayAct(u, time.Now()) {
			return true
		}
		heal, err := install.HealOrchardController(ctx, install.ExecRunner{}, install.Options{GroveVersion: Version}, cfgDir, reachable)
		if heal.Restarted {
			lastRestart = time.Now()
		}
		why := strings.Join(heal.Why, "; ")
		switch {
		case err != nil:
			slog.Warn("serve: could not move the Orchard controller onto the rendered unit", "why", why, "rolledBack", heal.RolledBack, "err", err)
		case heal.Restarted:
			slog.Info("serve: reloaded the Orchard controller onto the rendered unit", "why", why)
		case heal.Rewrote:
			slog.Info("serve: rewrote the Orchard controller's plist to the rendered one", "why", why)
		}
		return false
	})
}

// nomadSandboxClientHealthy asks the control plane's own Nomad client, on loopback, whether it runs.
func nomadSandboxClientHealthy(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, install.NomadSandboxClientHealthURL, nil)
	if err != nil {
		return err
	}
	resp, err := (&http.Client{Transport: &http.Transport{Proxy: nil, DisableKeepAlives: true}}).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return nil
}

// controllerHealLoop calls look after controllerHealFirst, then every controllerHealInterval, or
// controllerHealBusy after a look that found a job running.
func controllerHealLoop(ctx context.Context, after func(time.Duration) <-chan time.Time, look func() (busy bool)) {
	wait := controllerHealFirst
	for {
		select {
		case <-ctx.Done():
			return
		case <-after(wait):
		}
		wait = controllerHealInterval
		if look() {
			wait = controllerHealBusy
		}
	}
}

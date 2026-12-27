package cli

import (
	"context"
	"log/slog"
	"strings"
	"time"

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
	// controllerRestartBackoff spaces reloads: one that didn't clear the drift is not repeated
	// every half hour.
	controllerRestartBackoff = 24 * time.Hour
)

// runControllerHeal keeps this control plane's Orchard controller on the rendered LaunchAgent
// (install.HealOrchardController), only while idle says no job is pending or running.
func runControllerHeal(ctx context.Context, cfgDir string, oc orchard.Client, idle func(context.Context) bool) {
	var lastRestart time.Time
	reachable := func(ctx context.Context) error {
		ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		_, err := oc.ListWorkers(ctx)
		return err
	}
	controllerHealLoop(ctx, time.After, func() (busy bool) {
		if !lastRestart.IsZero() && time.Since(lastRestart) < controllerRestartBackoff {
			return false
		}
		if !idle(ctx) {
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

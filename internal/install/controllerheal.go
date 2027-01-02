package install

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/gm2211/grove/internal/config"
)

// Waits of HealOrchardController, variables so tests don't sleep.
var (
	controllerHealPoll     = 5 * time.Second
	controllerHealDeadline = 2 * time.Minute
	controllerHealSettle   = time.Second
)

// ControllerHeal says what HealOrchardController did.
type ControllerHeal struct {
	// Rewrote: the controller's plist on disk was not the one grove renders, and now is.
	Rewrote bool
	// Restarted: the running controller differed from the rendered unit (flags, program, or a
	// bootstrap admin token in its environment) and was reloaded onto it.
	Restarted bool
	// RolledBack: the reloaded controller never answered, so the plist was put back to what was
	// running before (without any bootstrap token) and reloaded again.
	RolledBack bool
	// Why lists the drift that was found, in doctor's words.
	Why []string
}

// HealOrchardController keeps a macOS control plane's Orchard controller on the LaunchAgent grove
// renders, so a drift `grove doctor` reports doesn't wait for an operator:
//
//   - a plist on disk that differs from the rendered one is rewritten (an older grove rendered a
//     bare `controller run`, which a reboot would start listening on every interface with TLS,
//     cutting off every worker);
//   - a running controller that differs from the rendered unit, or holds
//     ORCHARD_BOOTSTRAP_ADMIN_TOKEN in its environment, is reloaded onto it (bootout, then
//     bootstrap: launchd keeps a job's old arguments and environment until then).
//
// The caller decides when: never while a job reaches its VM through Orchard (the reload pauses
// scheduling for seconds; running VMs keep running and workers reconnect). After a reload it waits for
// reachable to succeed; if it never does, it puts back a plist with the arguments that were
// running (never the token) and reloads that, so a bad render can't take the fleet down. The token
// value is never read: only its name is compared.
func HealOrchardController(ctx context.Context, r Runner, opts Options, cfgDir string, reachable func(context.Context) error) (ControllerHeal, error) {
	var heal ControllerHeal
	if opts.goos() != "darwin" || !controllerUnitInstalled(opts) {
		return heal, nil
	}
	cfg, err := loadOrInitConfig(cfgDir)
	if err != nil {
		return heal, err
	}
	if err := updateControllerOrchard(ctx, r, opts, cfgDir, cfg, &heal); err != nil {
		return heal, err
	}
	program, args, ok := expectedControllerUnit(ctx, r, opts, cfg)
	if !ok {
		return heal, nil // nothing to render from: the doctor says so
	}
	plistPath := filepath.Join(opts.LaunchAgentsDir(), orchardControllerLabel+".plist")
	background := controllerInBackground(ctx, r, plistPath)
	want, err := renderControllerPlist(opts, cfgDir, program, args, background)
	if err != nil {
		return heal, err
	}
	onDisk, err := os.ReadFile(plistPath)
	if err != nil {
		return heal, err
	}

	restart := false
	for _, c := range checkOrchardControllerDrift(ctx, r, opts, cfg) {
		if !c.OK && !c.Warn {
			restart = true
			heal.Why = append(heal.Why, c.Name+": "+c.Detail)
		}
	}
	if string(onDisk) != want {
		if err := writeFile(plistPath, want); err != nil {
			return heal, fmt.Errorf("rewrite %s: %w", plistPath, err)
		}
		heal.Rewrote = true
		heal.Why = append(heal.Why, "the controller's plist was not the one grove renders")
	}
	if !restart {
		return heal, nil
	}

	// What to go back to: the arguments that were running, with the rendered environment (so
	// never a bootstrap token). Without them there is no way back, so nothing is reloaded.
	domain, _, loaded := loadedController(ctx, r)
	run, ok := inspectRunningController(ctx, r, opts)
	if !loaded || !ok || len(run.Argv) == 0 {
		return heal, errors.New("could not read the running controller's arguments, so it was not reloaded")
	}
	rollback, err := renderControllerPlist(opts, cfgDir, run.Argv[0], run.Argv[1:], background)
	if err != nil {
		return heal, err
	}
	if err := reloadController(ctx, r, domain, plistPath); err != nil {
		// The job is out of launchd now: never leave the fleet without a controller.
		if werr := writeFile(plistPath, rollback); werr != nil {
			return heal, fmt.Errorf("%w; putting the old plist back failed too: %v", err, werr)
		}
		heal.RolledBack = true
		if rerr := reloadController(ctx, r, domain, plistPath); rerr != nil {
			return heal, fmt.Errorf("%w; loading the old plist failed too: %v", err, rerr)
		}
		return heal, fmt.Errorf("%w; put back what was running", err)
	}
	heal.Restarted = true
	if err := waitReachable(ctx, reachable); err == nil {
		return heal, nil
	} else {
		if werr := writeFile(plistPath, rollback); werr != nil {
			return heal, fmt.Errorf("the reloaded controller never answered (%v), and putting the old plist back failed: %w", err, werr)
		}
		heal.RolledBack = true
		if rerr := reloadController(ctx, r, domain, plistPath); rerr != nil {
			return heal, fmt.Errorf("the reloaded controller never answered (%v), and reloading the old one failed: %w", err, rerr)
		}
		return heal, fmt.Errorf("the reloaded controller never answered (%v); put back what was running", err)
	}
}

// updateControllerOrchard puts the pinned Orchard in place when fleet.yaml has a private pool and the
// installed one can't be told to allow its model folder, so the reload that follows can. A symlink
// is the worker app's binary, which this Mac's worker install updates.
func updateControllerOrchard(ctx context.Context, r Runner, opts Options, cfgDir string, cfg *config.Config, heal *ControllerHeal) error {
	fleetPath := cfg.Fleet
	if fleetPath == "" {
		fleetPath = filepath.Join(cfgDir, "fleet.yaml")
	}
	program := filepath.Join(orchardBinDir(opts), orchardBinName)
	if _, models := fleetHostDirs(fleetPath); !models || orchardTakesHostDirPolicies(ctx, r, program) {
		return nil
	}
	if info, err := os.Lstat(program); err != nil || !info.Mode().IsRegular() {
		return nil
	}
	if err := ensureOrchardBinary(ctx, r, opts, program, io.Discard); err != nil {
		return fmt.Errorf("update the controller's Orchard for the private pool: %w", err)
	}
	heal.Why = append(heal.Why, "the controller's Orchard could not allow the private pool's model folder")
	return os.WriteFile(orchardCommitPath(program), []byte(OrchardForkCommit+"\n"), 0o644)
}

// renderControllerPlist renders the controller's LaunchAgent as the control-plane install does.
func renderControllerPlist(opts Options, cfgDir, program string, args []string, background bool) (string, error) {
	logDir := opts.LogDir()
	return RenderLaunchAgent(LaunchAgentSpec{
		Label: orchardControllerLabel, Program: program, Args: args,
		Env:       map[string]string{"ORCHARD_HOME": controlPlaneOrchardHome(cfgDir)},
		KeepAlive: true, RunAtLoad: true, Background: background,
		StdoutPath: filepath.Join(logDir, "orchard-controller.log"),
		StderrPath: filepath.Join(logDir, "orchard-controller.err.log"),
	})
}

// reloadController boots the controller's job out of domain (loadedController's) and back in from
// plistPath. Bootstrap right after bootout can fail while launchd still tears the old job down,
// so it is retried briefly.
func reloadController(ctx context.Context, r Runner, domain, plistPath string) error {
	_, _, _ = r.Run(ctx, "launchctl", "bootout", domain+"/"+orchardControllerLabel)
	var err error
	for i := 0; i < 5; i++ {
		if _, _, err = r.Run(ctx, "launchctl", "bootstrap", domain, plistPath); err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(controllerHealSettle):
		}
	}
	return fmt.Errorf("launchctl bootstrap %s %s: %w", domain, plistPath, err)
}

func waitReachable(ctx context.Context, reachable func(context.Context) error) error {
	deadline := time.Now().Add(controllerHealDeadline)
	for {
		err := reachable(ctx)
		if err == nil {
			return nil
		}
		if time.Now().After(deadline) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(controllerHealPoll):
		}
	}
}

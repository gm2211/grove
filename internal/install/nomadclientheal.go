package install

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

const nomadSandboxClientService = "nomad-sandbox-client"

// nomadSandboxClientHead is where nomadSandboxClientGC goes in a config an older grove rendered.
const nomadSandboxClientHead = "\nclient {\n  enabled = true\n"

// NomadSandboxClientHealthURL answers 200 once the control plane's own Nomad client runs. It is
// bound to loopback (RenderNomadSandboxClientConfig) and needs no token.
var NomadSandboxClientHealthURL = fmt.Sprintf("http://127.0.0.1:%d/v1/agent/health?type=client", sandboxClientHTTPPort)

// HealNomadSandboxClient gives a control plane set up by an older grove the client settings that
// keep a finished job's log (nomadSandboxClientGC), so nobody has to run `grove install` for them:
// it adds them to the config grove rendered, touching nothing else in it, and restarts that client.
// The caller makes sure no job runs through it. A client that isn't healthy afterwards gets its old
// config back. It reports whether it changed anything.
func HealNomadSandboxClient(ctx context.Context, r Runner, opts Options, cfgDir string, healthy func(context.Context) error) (bool, error) {
	path := nomadSandboxClientConfPath(cfgDir)
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) || (err == nil && !info.Mode().IsRegular()) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	old, err := os.ReadFile(path)
	if err != nil {
		return false, err
	}
	conf := string(old)
	if !strings.HasPrefix(conf, "# Managed by grove install.") || strings.Contains(conf, "gc_disk_usage_threshold") ||
		strings.Count(conf, nomadSandboxClientHead) != 1 {
		return false, nil // current already, or not the file grove rendered
	}
	restart, ok := nomadSandboxClientRestart(ctx, r, opts)
	if !ok {
		return false, nil // not loaded: it reads the config an install writes when it starts
	}
	if err := writeFile(path, strings.Replace(conf, nomadSandboxClientHead, nomadSandboxClientHead+nomadSandboxClientGC, 1)); err != nil {
		return false, fmt.Errorf("rewrite %s: %w", filepath.Base(path), err)
	}
	err = restart()
	if err == nil {
		err = waitReachable(ctx, healthy)
	}
	if err == nil {
		return true, nil
	}
	if werr := writeFile(path, conf); werr != nil {
		return true, fmt.Errorf("the restarted Nomad client is not healthy (%v), and putting its old config back failed: %w", err, werr)
	}
	if rerr := restart(); rerr != nil {
		return false, fmt.Errorf("the restarted Nomad client is not healthy (%v), and restarting it on its old config failed: %w", err, rerr)
	}
	return false, fmt.Errorf("the restarted Nomad client is not healthy (%w); put its old config back", err)
}

// nomadSandboxClientRestart returns what restarts the client where it is loaded: gui/<uid>, or
// user/<uid> for an account with no screen session. ok is false when it isn't loaded.
func nomadSandboxClientRestart(ctx context.Context, r Runner, opts Options) (restart func() error, ok bool) {
	if opts.goos() != "darwin" {
		unit := "grove-" + nomadSandboxClientService + ".service"
		if _, _, err := r.Run(ctx, "systemctl", "--user", "is-active", "--quiet", unit); err != nil {
			return nil, false
		}
		return func() error { return restartUserService(ctx, r, false, nomadSandboxClientService) }, true
	}
	for _, kind := range []string{"gui", "user"} {
		target := fmt.Sprintf("%s/%d/com.grove.%s", kind, os.Getuid(), nomadSandboxClientService)
		if _, _, err := r.Run(ctx, "launchctl", "print", target); err == nil {
			return func() error {
				_, _, err := r.Run(ctx, "launchctl", "kickstart", "-k", target)
				return err
			}, true
		}
	}
	return nil, false
}

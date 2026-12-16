package install

import (
	"context"
	"strings"
	"testing"
)

// A test run on a worker Mac must never reach that Mac's own services, whichever Runner method or
// path it goes through.
func TestExecRunner_RefusesHostControlInTests(t *testing.T) {
	ctx, r := context.Background(), ExecRunner{}
	for _, name := range []string{"launchctl", "/bin/launchctl", "kill", "/usr/bin/sudo", "systemctl", "brew"} {
		_, _, run := r.Run(ctx, name, "--version")
		_, _, stdin := r.RunWithStdin(ctx, "x", name, "--version")
		_, _, tty := r.RunWithStdinAttached(ctx, "x", name, "--version")
		for method, err := range map[string]error{
			"Run": run, "RunWithStdin": stdin, "RunWithStdinAttached": tty,
			"RunAttached": r.RunAttached(ctx, name, "--version"), "RunStreaming": r.RunStreaming(ctx, "x", name, "--version"),
		} {
			if err == nil || !strings.Contains(err.Error(), "refused") {
				t.Errorf("%s(%s) = %v, want a refusal", method, name, err)
			}
		}
	}
	if _, _, err := r.Run(ctx, "/bin/sh", "-c", "true"); err != nil {
		t.Errorf("an ordinary program must still run: %v", err)
	}
}

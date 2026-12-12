package install

import (
	"slices"
	"testing"
)

func TestTailscaleCLIEnv_AddsSHLVLUnderLaunchd(t *testing.T) {
	base := []string{"PATH=/usr/bin:/bin", "HOME=/Users/w"}
	for _, name := range []string{tailscaleStandaloneBinary, "/usr/local/bin/tailscale", "tailscale"} {
		env, ok := tailscaleCLIEnv("darwin", name, base)
		if !ok || !slices.Contains(env, "SHLVL=1") {
			t.Fatalf("%s: env %v ok %v, want SHLVL=1 added", name, env, ok)
		}
		if len(base) != 2 {
			t.Fatalf("caller's environ was modified: %v", base)
		}
	}
}

func TestTailscaleCLIEnv_LeavesOthersAlone(t *testing.T) {
	cases := []struct {
		goos, name string
		environ    []string
	}{
		{"darwin", "/usr/bin/security", nil},
		{"linux", "/usr/bin/tailscale", nil},
		{"darwin", tailscaleStandaloneBinary, []string{"SHLVL=2"}},
	}
	for _, c := range cases {
		if env, ok := tailscaleCLIEnv(c.goos, c.name, c.environ); ok {
			t.Fatalf("%+v: changed env to %v", c, env)
		}
	}
}

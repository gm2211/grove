package cli

import (
	"os"
	"os/user"
	"testing"
)

// Under systemd the agent starts with no $HOME; ensureHome must restore it so config.Load finds
// the node's config.
func TestEnsureHome_SetsHomeWhenUnset(t *testing.T) {
	u, err := user.Current()
	if err != nil || u.HomeDir == "" {
		t.Skip("no current user home to compare against")
	}
	t.Setenv("HOME", "")
	ensureHome()
	if got := os.Getenv("HOME"); got != u.HomeDir {
		t.Fatalf("HOME = %q, want %q", got, u.HomeDir)
	}
}

func TestEnsureHome_KeepsExistingHome(t *testing.T) {
	t.Setenv("HOME", "/some/where")
	ensureHome()
	if got := os.Getenv("HOME"); got != "/some/where" {
		t.Fatalf("HOME = %q, want it untouched", got)
	}
}

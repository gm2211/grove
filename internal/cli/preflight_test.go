package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gm2211/grove/internal/config"
)

// The fleet grove runs on must stay valid: a release that refuses it takes that fleet down.
func TestPreflight_AcceptsTheLiveFleet(t *testing.T) {
	if err := preflight(&config.Config{Fleet: filepath.Join("testdata", "live-fleet.yaml")}); err != nil {
		t.Fatal(err)
	}
}

func TestPreflight_RefusesAFleetItCannotRun(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fleet.yaml")
	if err := os.WriteFile(path, []byte(`{"pools":[{"name":"Not A Name"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := preflight(&config.Config{Fleet: path}); err == nil || !strings.Contains(err.Error(), "invalid fleet") {
		t.Fatalf("err = %v", err)
	}
}

// A worker has no fleet file, or a config that names one it doesn't have.
func TestPreflight_NeedsNoFleetFile(t *testing.T) {
	for _, path := range []string{"", filepath.Join(t.TempDir(), "gone.yaml")} {
		if err := preflight(&config.Config{Fleet: path}); err != nil {
			t.Errorf("%q: %v", path, err)
		}
	}
}

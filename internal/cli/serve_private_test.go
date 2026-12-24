package cli

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/gm2211/grove/internal/config"
)

// TestPoolConfigs_PrivateModels: an offline macOS pool's private models and server reach dispatch.
func TestPoolConfigs_PrivateModels(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fleet.yaml")
	spec := `
pools:
  - name: private
    os: macos
    image: ghcr.io/example/macos:latest
    perWorker: 1
    network: offline
    privateModels:
      models: [qwen3-14b]
      server: mlx/bin/mlx_lm.server
  - name: sealed
    os: macos
    image: ghcr.io/example/macos:latest
    perWorker: 1
    network: isolated
`
	if err := os.WriteFile(path, []byte(spec), 0o600); err != nil {
		t.Fatal(err)
	}
	pools, err := poolConfigs(&config.Config{Fleet: path})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, pc := range pools {
		got[pc.Name] = true
		switch pc.Name {
		case "private":
			if !pc.Isolated || !pc.Offline || !slices.Equal(pc.PrivateModels, []string{"qwen3-14b"}) || pc.PrivateServer != "mlx/bin/mlx_lm.server" {
				t.Fatalf("private pool config %+v", pc)
			}
		case "sealed":
			if pc.Offline || pc.PrivateModels != nil {
				t.Fatalf("an isolated pool runs private jobs: %+v", pc)
			}
		}
	}
	if !got["private"] || !got["sealed"] {
		t.Fatalf("pools %v", got)
	}
}

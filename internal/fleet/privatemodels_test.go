package fleet

import (
	"context"
	"strings"
	"testing"

	"github.com/gm2211/grove/internal/orchard"
)

func privateModelsPool() Pool {
	pool := isolatedMacOSPool()
	pool.Network = NetworkOffline
	pool.PrivateModels = &PrivateModelsConfig{Models: []string{"qwen3-14b"}, Server: "mlx/bin/mlx_lm.server"}
	return pool
}

// TestSpecValidate_PrivateModels: private models only in an offline macOS pool, with plain names.
func TestSpecValidate_PrivateModels(t *testing.T) {
	if err := (&Spec{Pools: []Pool{privateModelsPool()}}).Validate(); err != nil {
		t.Fatalf("an offline macOS pool with a model: %v", err)
	}
	for name, mutate := range map[string]func(*Pool){
		"isolated":       func(p *Pool) { p.Network = NetworkIsolated },
		"shared":         func(p *Pool) { p.Network = "" },
		"linux":          func(p *Pool) { p.Name = "linux"; p.Image = "ghcr.io/example/linux:latest" },
		"no models":      func(p *Pool) { p.PrivateModels.Models = nil },
		"model path":     func(p *Pool) { p.PrivateModels.Models = []string{"../home"} },
		"model dotdot":   func(p *Pool) { p.PrivateModels.Models = []string{".."} },
		"server escapes": func(p *Pool) { p.PrivateModels.Server = "../bin/sh" },
		"server abs":     func(p *Pool) { p.PrivateModels.Server = "/bin/sh" },
		"server dot":     func(p *Pool) { p.PrivateModels.Server = "a/../b" },
		"server quote":   func(p *Pool) { p.PrivateModels.Server = "a'b" },
	} {
		p := privateModelsPool()
		mutate(&p)
		if p.Name == "linux" {
			p.OS = "linux"
		}
		if err := (&Spec{Pools: []Pool{p}}).Validate(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// TestPlan_PrivateModelsShareIsReadOnlyAndFixed: the VM shares only PrivateModelsPath, read-only.
func TestPlan_PrivateModelsShareIsReadOnlyAndFixed(t *testing.T) {
	client := &fakeOrchardClient{workers: []orchard.Worker{onlineWorker("mac1")}}
	r := &Reconciler{Client: client, Spec: &Spec{Pools: []Pool{privateModelsPool()}}, Options: isolatedOptions()}
	plan, err := r.Plan(context.Background())
	if err != nil || len(plan.Creates) != 1 {
		t.Fatalf("Plan: %+v, %v", plan, err)
	}
	dirs := plan.Creates[0].Spec.HostDirs
	if len(dirs) != 1 || dirs[0] != (orchard.HostDir{Name: "grove-models", Path: "/Users/Shared/grove-models", ReadOnly: true}) {
		t.Fatalf("host dirs %+v", dirs)
	}
	if !strings.HasPrefix(dirs[0].Path, "/Users/Shared/") {
		t.Fatal("the model share is not outside every home directory")
	}
}

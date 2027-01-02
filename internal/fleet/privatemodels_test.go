package fleet

import (
	"context"
	"slices"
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
	client := &fakeOrchardClient{workers: []orchard.Worker{modelWorker("mac1")}}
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

// modelWorker is an online worker whose Mac has the model folder.
func modelWorker(name string) orchard.Worker {
	w := onlineWorker(name)
	labels := map[string]string{WorkerLabelPrivateModels: "true"}
	for k, v := range w.Labels {
		labels[k] = v
	}
	w.Labels = labels
	return w
}

// TestPlan_PrivatePoolRunsOnlyWhereTheModelsAre: a Mac with no model folder gets no private VM, and
// a workerSelector still narrows the ones that have it.
func TestPlan_PrivatePoolRunsOnlyWhereTheModelsAre(t *testing.T) {
	client := &fakeOrchardClient{workers: []orchard.Worker{onlineWorker("mac1"), modelWorker("mac2"), modelWorker("mac3")}}
	client.workers[2].Labels["rack"] = "2"
	for name, tc := range map[string]struct {
		selector map[string]string
		want     []string
	}{
		"any Mac with models": {nil, []string{"mac2", "mac3"}},
		"narrowed":            {map[string]string{"rack": "2"}, []string{"mac3"}},
	} {
		pool := privateModelsPool()
		pool.WorkerSelector = tc.selector
		r := &Reconciler{Client: client, Spec: &Spec{Pools: []Pool{pool}}, Options: isolatedOptions()}
		plan, err := r.Plan(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, c := range plan.Creates {
			got = append(got, c.Worker)
		}
		slices.Sort(got)
		if !slices.Equal(got, tc.want) {
			t.Errorf("%s: private VMs on %v, want %v", name, got, tc.want)
		}
	}
	pool := privateModelsPool()
	pool.WorkerSelector = map[string]string{"rack": "2"}
	pool.Selector()
	if len(pool.WorkerSelector) != 1 {
		t.Errorf("Selector changed the pool's own workerSelector: %v", pool.WorkerSelector)
	}
}

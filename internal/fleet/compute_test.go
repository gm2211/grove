package fleet

import (
	"strings"
	"testing"

	"github.com/gm2211/grove/internal/compute"
	"github.com/gm2211/grove/internal/orchard"
)

func metalLabels(mem string) map[string]string {
	return map[string]string{compute.LabelBackend: "metal", compute.LabelMemory: mem, compute.LabelModel: "apple-m5-max", compute.LabelCores: "40"}
}

func TestComputeOffers(t *testing.T) {
	one := 1
	zero := 0
	spec := &Spec{Pools: []Pool{
		{Network: NetworkShared, Name: "macos", Image: "img", PerWorker: 1, Memory: 8192},
		{Network: NetworkShared, Name: "metal", OS: OSMacOS, Image: "img", Memory: 98304, MinPerWorker: &zero, MaxPerWorker: &one, GPU: &PoolGPU{Backend: compute.BackendMetal}},
	}}
	workers := []orchard.Worker{
		{Name: "studio", Labels: map[string]string{}},
		{Name: "m5", Labels: metalLabels("131072")},
		{Name: "air", Labels: metalLabels("16384"), Offline: true},
		{Name: "junk", Labels: map[string]string{compute.LabelBackend: "metal"}},
		{Name: "small", Labels: metalLabels("65536"), Resources: map[string]uint64{"memory-mib": 65536}},
	}
	got := spec.ComputeOffers(workers, nil)
	if len(got) != 2 {
		t.Fatalf("got %+v", got)
	}
	if got[0].Worker != "air" || got[0].Online || got[0].UsableMemoryMiB != 12288 {
		t.Errorf("air: %+v", got[0])
	}
	if got[1].Worker != "m5" || !got[1].Available() || got[1].UsableMemoryMiB != 73728 || got[1].Pool != "metal" {
		t.Errorf("m5: %+v", got[1])
	}
}

func TestGPUPoolSelectorAndOS(t *testing.T) {
	p := Pool{Network: NetworkShared, Name: "metal", OS: OSMacOS, WorkerSelector: map[string]string{"site": "home"}, GPU: &PoolGPU{Backend: compute.BackendMetal}}
	sel := p.Selector()
	if sel["gpu"] != "metal" || sel["site"] != "home" || len(p.WorkerSelector) != 1 {
		t.Fatalf("selector %v (pool's own %v)", sel, p.WorkerSelector)
	}
	if !p.MacOS() || (Pool{Name: "linux"}).MacOS() || !(Pool{Name: "macos"}).MacOS() {
		t.Fatal("MacOS")
	}
	// A Mac without the GPU label never gets the GPU pool's VM image.
	spec := &Spec{Pools: []Pool{p}}
	if imgs := spec.VMImagesFor(map[string]string{"site": "home"}); len(imgs) != 0 {
		t.Fatalf("images %v", imgs)
	}
}

func TestValidateGPUPool(t *testing.T) {
	base := func(mod func(*Pool)) error {
		p := Pool{Network: NetworkShared, Name: "metal", OS: OSMacOS, Image: "img", PerWorker: 1, GPU: &PoolGPU{Backend: compute.BackendMetal}}
		mod(&p)
		return (&Spec{Pools: []Pool{p}}).Validate()
	}
	if err := base(func(*Pool) {}); err != nil {
		t.Fatalf("valid metal pool: %v", err)
	}
	for name, tc := range map[string]struct {
		mod  func(*Pool)
		want string
	}{
		"linux metal":  {func(p *Pool) { p.OS = "" }, "needs a macOS pool"},
		"cuda vm pool": {func(p *Pool) { p.GPU.Backend = compute.BackendCUDA }, "GPU nodes"},
		"bad backend":  {func(p *Pool) { p.GPU.Backend = "rocm" }, "gpu.backend must be"},
		"sealed":       {func(p *Pool) { p.Network = NetworkIsolated }, "sealed"},
		"bad os":       {func(p *Pool) { p.OS = "windows" }, "os must be"},
		"macos linux":  {func(p *Pool) { p.Name = "macos"; p.OS = OSLinux; p.GPU = nil }, "runs macOS guests"},
	} {
		if err := base(tc.mod); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err %v, want %q", name, err, tc.want)
		}
	}
}

func TestGPUNodePool(t *testing.T) {
	cuda := Pool{Network: NetworkShared, Name: "cuda", GPU: &PoolGPU{Backend: compute.BackendCUDA}, Environments: &PoolEnvironments{Allow: []string{"docker.io/pytorch/"}}}
	if err := (&Spec{Pools: []Pool{cuda}}).Validate(); err != nil {
		t.Fatalf("valid node pool: %v", err)
	}
	if !cuda.Nodes() || cuda.MacOS() {
		t.Fatal("Nodes/MacOS")
	}
	spec := &Spec{Pools: []Pool{cuda}}
	rtx := compute.GPU{Backend: compute.BackendCUDA, Vendor: "nvidia", Model: "nvidia-geforce-rtx-5080", MemoryMiB: 16303, ComputeCapability: "12.0", Count: 1}
	got := spec.ComputeOffers(nil, []GPUNode{
		{Name: "g-windows", Pool: "cuda", GPU: rtx, Online: true},
		{Name: "other", Pool: "elsewhere", GPU: rtx, Online: true},
	})
	if len(got) != 1 || got[0].Worker != "g-windows" || got[0].UsableMemoryMiB != 16303 || !got[0].Available() {
		t.Fatalf("offers %+v", got)
	}
}

package fleet

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/gm2211/grove/internal/compute"
	"github.com/gm2211/grove/internal/nomad"
	"github.com/gm2211/grove/internal/orchard"
	"github.com/gm2211/grove/internal/pki"
)

func TestCloudPool_Validates(t *testing.T) {
	cloud := Pool{Name: "cloud", Cloud: &PoolCloud{}, Environments: &PoolEnvironments{Allow: []string{"docker.io/library/"}}}
	if err := (&Spec{Pools: []Pool{cloud}}).Validate(); err != nil {
		t.Fatalf("a plain cloud pool: %v", err)
	}
	if !cloud.CloudNodes() || !cloud.Machines() || cloud.Nodes() || cloud.MacOS() {
		t.Fatalf("CloudNodes=%v Machines=%v Nodes=%v MacOS=%v", cloud.CloudNodes(), cloud.Machines(), cloud.Nodes(), cloud.MacOS())
	}
	one := 1
	for name, tc := range map[string]struct {
		mut  func(*Pool)
		want string
	}{
		"macos":          {func(p *Pool) { p.OS = "macos" }, "not macOS"},
		"gpu":            {func(p *Pool) { p.GPU = &PoolGPU{Backend: compute.BackendCUDA} }, "gpu pool"},
		"image":          {func(p *Pool) { p.Image = "ghcr.io/x/y:1" }, "no image"},
		"sealed":         {func(p *Pool) { p.Network = NetworkIsolated }, "not sealed"},
		"perWorker":      {func(p *Pool) { p.PerWorker = 1 }, "no VMs"},
		"maxPerWorker":   {func(p *Pool) { p.MaxPerWorker = &one }, "no VMs"},
		"fallback":       {func(p *Pool) { p.Fallback = "linux" }, "never move"},
		"workerSelector": {func(p *Pool) { p.WorkerSelector = map[string]string{"x": "y"} }, "workerSelector"},
	} {
		t.Run(name, func(t *testing.T) {
			p := Pool{Name: "cloud", Cloud: &PoolCloud{}}
			tc.mut(&p)
			linux := Pool{Name: "linux", Image: "l", PerWorker: 1}
			err := (&Spec{Pools: []Pool{p, linux}}).Validate()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want one naming %q", err, tc.want)
			}
		})
	}
}

// No job moves into a cloud pool by fallback, and a cloud pool's jobs move nowhere: a cloud pool
// is opt-in, job by job.
func TestCloudPool_NeverAFallback(t *testing.T) {
	cloud := Pool{Name: "cloud", Cloud: &PoolCloud{}}
	linux := Pool{Name: "linux", Image: "l", PerWorker: 1, Fallback: "cloud"}
	spec := &Spec{Pools: []Pool{linux, cloud}}
	if err := spec.Validate(); err != nil {
		t.Fatalf("an older fleet.yaml naming a cloud fallback still loads: %v", err)
	}
	if got := spec.FallbackFor(linux); got != "" {
		t.Fatalf("FallbackFor(linux) = %q, want none", got)
	}
	if got := spec.FallbackFor(cloud); got != "" {
		t.Fatalf("FallbackFor(cloud) = %q, want none", got)
	}
}

type cloudCerts struct{}

func (cloudCerts) IssueNode(name string, now time.Time, d time.Duration) (pki.NodeCert, error) {
	return pki.NodeCert{Cert: "CERT " + name, Key: "KEY", NotAfter: now.Add(d)}, nil
}

type cloudIntros struct{ pools []string }

func (c *cloudIntros) CreateIntroToken(_ context.Context, name, pool string, _ time.Duration) (string, error) {
	c.pools = append(c.pools, pool)
	return "intro-" + name, nil
}

type cloudNodePools struct{}

func (cloudNodePools) EnsureNodePool(context.Context, string, string) error { return nil }

type cloudNodeList struct{}

func (cloudNodeList) ListNodeSummaries(context.Context) ([]nomad.NodeSummary, error) { return nil, nil }

// A cloud node gets an identity only in a pool that is a cloud pool in fleet.yaml now.
func TestCloudIdentity_OnlyACloudPool(t *testing.T) {
	spec := &Spec{Pools: []Pool{{Name: "cloud", Cloud: &PoolCloud{}}, {Name: "linux", Image: "l", PerWorker: 1}, {Name: "cuda", GPU: &PoolGPU{Backend: compute.BackendCUDA}}}}
	intros := &cloudIntros{}
	e := &GPUNodeEnroller{
		Spec: func() (*Spec, error) { return spec, nil }, CA: "CA", Certs: cloudCerts{}, Intros: intros,
		Pools: cloudNodePools{}, Nodes: cloudNodeList{}, RPCAddress: "100.64.0.1:4647",
	}
	id, err := e.CloudIdentity(context.Background(), "hetzner-1", "cloud")
	if err != nil || id.NodePool != "cloud" || id.IntroToken == "" || len(id.Servers) != 1 {
		t.Fatalf("CloudIdentity = %+v, %v", id, err)
	}
	for _, pool := range []string{"linux", "cuda", "nope"} {
		if _, err := e.CloudIdentity(context.Background(), "hetzner-1", pool); err == nil {
			t.Errorf("pool %s: issued an identity outside a cloud pool", pool)
		}
	}
	if len(intros.pools) != 1 || intros.pools[0] != "cloud" {
		t.Fatalf("introduction tokens minted for %v", intros.pools)
	}
}

func TestPlan_CloudPoolMakesNoVM(t *testing.T) {
	client := &fakeOrchardClient{workers: []orchard.Worker{onlineWorker("mac1")}}
	r := &Reconciler{Client: client, Spec: &Spec{Pools: []Pool{{Name: "cloud", Cloud: &PoolCloud{}}}}}
	plan, err := r.Plan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Creates) != 0 {
		t.Fatalf("a cloud pool created VMs: %+v", plan.Creates)
	}
}

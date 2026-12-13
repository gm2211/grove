package fleet

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/gm2211/grove/internal/nomad"
	"github.com/gm2211/grove/internal/orchard"
)

func TestPlan_RebuildsANotJoinedVMItsWorkerAskedAboutOnce(t *testing.T) {
	pool := basePool()
	now := time.Date(2026, 12, 13, 9, 0, 0, 0, time.UTC)
	rej := &RejoinRequests{}
	r := &Reconciler{Spec: &Spec{Pools: []Pool{pool}}, Options: Options{Now: func() time.Time { return now }, Rejoins: rej}}
	name := VMName(pool.Name, "mac1", 0)
	vm := existingFrom(r.vmSpec(pool, testWorker("mac1"), name))
	vm.Status = "running"
	vm.CreatedAt = now.Add(-time.Hour)
	client := &fakeOrchardClient{workers: []orchard.Worker{onlineWorker("mac1")}, vms: []orchard.VM{vm}}
	r.Client = client
	plan := func() Plan {
		t.Helper()
		p, err := r.Plan(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		return p
	}

	if !rej.Observe("mac1", []string{name}, now) {
		t.Fatal("first request refused")
	}
	if p := plan(); !p.Empty() {
		t.Fatalf("a tick that couldn't read the load deletes nothing: %+v", p)
	}
	r.Options.Load = &JobLoad{Busy: map[string]bool{name: true}}
	if p := plan(); !p.Empty() {
		t.Fatalf("a busy VM is never deleted: %+v", p)
	}
	r.Options.Load = &JobLoad{Busy: map[string]bool{}}
	p := plan()
	if len(p.Deletes) != 1 || len(p.Creates) != 1 || p.Deletes[0].Name != name {
		t.Fatalf("want the idle stuck VM rebuilt, got %+v", p)
	}
	if !strings.Contains(p.Deletes[0].Reason, "never joined Nomad") {
		t.Errorf("reason = %q", p.Deletes[0].Reason)
	}
	// Convergence: the replacement boots after the request; nothing more happens.
	vm.CreatedAt = now.Add(time.Minute)
	client.vms[0] = vm
	if p := plan(); !p.Empty() {
		t.Fatalf("the replacement is left alone (once only): %+v", p)
	}
}

func TestRejoinRebuild_OnlySnapshotVMsAndNeverSealed(t *testing.T) {
	now := time.Date(2026, 12, 13, 9, 0, 0, 0, time.UTC)
	rej := &RejoinRequests{}
	r := &Reconciler{Options: Options{Rejoins: rej, Load: &JobLoad{Busy: map[string]bool{}}}}
	old := orchard.VM{Name: "a", CreatedAt: now.Add(-time.Hour)}
	other := orchard.VM{Name: "b", CreatedAt: now.Add(-time.Hour)}
	rej.Observe("mac1", []string{"a"}, now)
	if r.rejoinRebuild(basePool(), "mac1", other) != "" {
		t.Error("a VM outside the snapshot was rebuilt")
	}
	if r.rejoinRebuild(basePool(), "mac2", old) != "" {
		t.Error("another worker's request applied")
	}
	if r.rejoinRebuild(basePool(), "mac1", old) == "" {
		t.Error("the snapshot VM was not rebuilt")
	}
	sealed := basePool()
	sealed.Network = NetworkIsolated
	if r.rejoinRebuild(sealed, "mac1", old) != "" {
		t.Error("a sealed pool's VM was rebuilt")
	}
	r.Options.Rejoins = nil
	if r.rejoinRebuild(basePool(), "mac1", old) != "" {
		t.Error("nil store rebuilt something")
	}
}

func TestRejoinRequests_RateLimit(t *testing.T) {
	now := time.Date(2026, 12, 13, 9, 0, 0, 0, time.UTC)
	rej := &RejoinRequests{}
	if rej.Observe("mac1", nil, now) {
		t.Error("an empty request was taken")
	}
	if !rej.Observe("mac1", []string{"a"}, now) {
		t.Fatal("first refused")
	}
	if rej.Observe("mac1", []string{"a"}, now.Add(RejoinMinInterval-time.Second)) {
		t.Error("a second request inside the interval was taken")
	}
	if !rej.Observe("mac2", []string{"b"}, now.Add(time.Second)) {
		t.Error("another worker is limited separately")
	}
	if !rej.Observe("mac1", []string{"a"}, now.Add(RejoinMinInterval)) {
		t.Error("a request after the interval was refused")
	}
	var none *RejoinRequests
	if none.Observe("mac1", []string{"a"}, now) {
		t.Error("nil store took a request")
	}
}

func TestWorkerVMsByWorker_Readiness(t *testing.T) {
	now := time.Date(2026, 12, 13, 9, 0, 0, 0, time.UTC)
	vms := []orchard.VM{
		{Name: VMName("p", "mac1", 0), Worker: "mac1", Status: "running"},
		{Name: VMName("p", "mac1", 1), Worker: "mac1", Status: "pending", StatusMessage: "pulling\x1b[31m image"},
		{Name: VMName("p", "mac2", 0), Worker: "mac2", Status: "running"},
	}
	nodes := []nomad.Node{{Name: VMName("p", "mac1", 0), Status: "ready"}, {Name: VMName("p", "mac2", 0), Status: "down"}}
	got := WorkerVMsByWorker(vms, nodes, now)
	if len(got["mac1"]) != 2 || !got["mac1"][0].NodeReady || got["mac1"][1].NodeReady {
		t.Fatalf("mac1: %+v", got["mac1"])
	}
	if got["mac2"][0].NodeReady {
		t.Error("a down node is not ready")
	}
	if strings.ContainsRune(got["mac1"][1].StatusMessage, 0x1b) {
		t.Errorf("control char kept: %q", got["mac1"][1].StatusMessage)
	}
	long := WorkerVMsByWorker([]orchard.VM{{Name: "x", Worker: "w", StatusMessage: strings.Repeat("a", 500)}}, nil, now)
	if len(long["w"][0].StatusMessage) > 200 {
		t.Error("message not capped")
	}
}

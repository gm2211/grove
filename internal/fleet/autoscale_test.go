package fleet

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/gm2211/grove/internal/orchard"
)

func intp(n int) *int { return &n }

func elasticSpec() *Spec {
	return &Spec{Pools: []Pool{
		{Network: NetworkShared, Name: "linux", Image: "l", CPU: 4, Memory: 8192, MinPerWorker: intp(0), MaxPerWorker: intp(2)},
		{Network: NetworkShared, Name: "macos", Image: "m", CPU: 4, Memory: 8192, MinPerWorker: intp(0), MaxPerWorker: intp(2)},
	}}
}

func mac(name string, slots uint64) orchard.Worker {
	return orchard.Worker{Name: name, Labels: map[string]string{}, Capabilities: []string{WorkerCapabilityGuestPasswordRotation}, Resources: map[string]uint64{
		"org.cirruslabs.tart-vms": slots, "logical-cores": 16, "memory-mib": 65536,
	}}
}

func runningVM(r *Reconciler, pool Pool, worker string, n int, created time.Time) orchard.VM {
	vm := existingFrom(r.vmSpec(pool, testWorker(worker), VMName(pool.Name, worker, n)))
	vm.Status = "running"
	vm.CreatedAt = created
	return vm
}

func TestScale_WaitingJobsAddOneVM(t *testing.T) {
	now := time.Date(2026, 10, 25, 12, 0, 0, 0, time.UTC)
	spec := elasticSpec()
	r := &Reconciler{Spec: spec, Client: &fakeOrchardClient{workers: []orchard.Worker{mac("studio", 2), mac("mbp", 2)}},
		Options: Options{Now: func() time.Time { return now }, Load: &JobLoad{Waiting: map[string]int{"linux": 5}}}}

	plan, err := r.Plan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Creates) != 1 || plan.Creates[0].Pool != "linux" || plan.Creates[0].Reason != "scale up: 5 job(s) waiting" {
		t.Fatalf("want exactly one Linux VM for 5 waiting jobs, got %+v", plan.Creates)
	}

	// While it boots, no second one.
	r.Client.(*fakeOrchardClient).vms = []orchard.VM{runningVM(r, spec.Pools[0], plan.Creates[0].Worker, 0, now.Add(-time.Minute))}
	plan, _ = r.Plan(context.Background())
	if !plan.Empty() {
		t.Fatalf("a booting VM must hold further scale-up, got %+v", plan)
	}
}

func TestScale_NoLoadKeepsCurrentSize(t *testing.T) {
	spec := elasticSpec()
	r := &Reconciler{Spec: spec}
	vm := runningVM(r, spec.Pools[1], "mbp", 0, time.Now())
	r.Client = &fakeOrchardClient{workers: []orchard.Worker{mac("mbp", 2)}, vms: []orchard.VM{vm}}
	plan, err := r.Plan(context.Background())
	if err != nil || !plan.Empty() {
		t.Fatalf("without load an elastic pool keeps what runs: plan=%+v err=%v", plan, err)
	}
}

func TestScale_IdleVMScaledDown(t *testing.T) {
	now := time.Date(2026, 10, 25, 12, 0, 0, 0, time.UTC)
	spec := elasticSpec()
	r := &Reconciler{Spec: spec, Options: Options{Now: func() time.Time { return now }}}
	vm := runningVM(r, spec.Pools[0], "studio", 0, now.Add(-time.Hour))
	r.Client = &fakeOrchardClient{workers: []orchard.Worker{mac("studio", 2)}, vms: []orchard.VM{vm}}

	r.Options.Load = &JobLoad{Busy: map[string]bool{vm.Name: false}, IdleSince: map[string]time.Time{vm.Name: now.Add(-5 * time.Minute)}}
	if plan, _ := r.Plan(context.Background()); !plan.Empty() {
		t.Fatalf("idle 5m is under IdleTimeout, got %+v", plan)
	}
	r.Options.Load.IdleSince[vm.Name] = now.Add(-20 * time.Minute)
	plan, _ := r.Plan(context.Background())
	if len(plan.Deletes) != 1 || plan.Deletes[0].Name != vm.Name || plan.Deletes[0].Reason != "scale down: idle for 20m" {
		t.Fatalf("want the idle VM removed, got %+v", plan.Deletes)
	}
}

func TestScale_FullHostSwapsIdleMacOSVMForLinux(t *testing.T) {
	now := time.Date(2026, 10, 25, 12, 0, 0, 0, time.UTC)
	spec := elasticSpec()
	r := &Reconciler{Spec: spec, Options: Options{Now: func() time.Time { return now }}}
	m0 := runningVM(r, spec.Pools[1], "mbp", 0, now.Add(-time.Hour))
	m1 := runningVM(r, spec.Pools[1], "mbp", 1, now.Add(-time.Hour))
	client := &fakeOrchardClient{workers: []orchard.Worker{mac("mbp", 2)}, vms: []orchard.VM{m0, m1}}
	r.Client = client
	load := &JobLoad{
		Waiting:   map[string]int{"linux": 3},
		Busy:      map[string]bool{m0.Name: true, m1.Name: false},
		IdleSince: map[string]time.Time{m1.Name: now.Add(-3 * time.Minute)},
		LastSwap:  map[string]time.Time{},
	}
	r.Options.Load = load

	plan, err := r.Plan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Creates) != 0 || len(plan.Deletes) != 1 || plan.Deletes[0].Name != m1.Name || !plan.Deletes[0].Swap {
		t.Fatalf("want the idle macOS VM swapped out (busy one kept), got %+v", plan)
	}

	tracker := &LoadTracker{lastSwap: load.LastSwap}
	tracker.Applied(plan, now)
	if _, ok := load.LastSwap["mbp"]; !ok {
		t.Fatal("an applied swap must start the worker's cooldown")
	}

	// Once the macOS VM is gone the Linux one fits.
	client.vms = []orchard.VM{m0}
	plan, _ = r.Plan(context.Background())
	if len(plan.Creates) != 1 || plan.Creates[0].Pool != "linux" || plan.Creates[0].Worker != "mbp" {
		t.Fatalf("want a Linux VM on mbp, got %+v", plan)
	}
}

func TestScale_NoSwapWhenOtherPoolHasWaitingJobs(t *testing.T) {
	now := time.Date(2026, 10, 25, 12, 0, 0, 0, time.UTC)
	spec := elasticSpec()
	r := &Reconciler{Spec: spec, Options: Options{Now: func() time.Time { return now }}}
	m0 := runningVM(r, spec.Pools[1], "mbp", 0, now.Add(-time.Hour))
	m1 := runningVM(r, spec.Pools[1], "mbp", 1, now.Add(-time.Hour))
	r.Client = &fakeOrchardClient{workers: []orchard.Worker{mac("mbp", 2)}, vms: []orchard.VM{m0, m1}}
	r.Options.Load = &JobLoad{
		Waiting:   map[string]int{"linux": 3, "macos": 1},
		Busy:      map[string]bool{m0.Name: false, m1.Name: false},
		IdleSince: map[string]time.Time{m0.Name: now.Add(-time.Hour), m1.Name: now.Add(-time.Hour)},
	}
	plan, _ := r.Plan(context.Background())
	if len(plan.Deletes) != 0 {
		t.Fatalf("a pool with its own waiting jobs gives up no VM, got %+v", plan.Deletes)
	}
}

func TestScale_MacOSLimitPerHost(t *testing.T) {
	now := time.Date(2026, 10, 25, 12, 0, 0, 0, time.UTC)
	spec := elasticSpec()
	spec.Pools[1].MaxPerWorker = intp(3)
	r := &Reconciler{Spec: spec, Options: Options{Now: func() time.Time { return now }}}
	m0 := runningVM(r, spec.Pools[1], "mbp", 0, now.Add(-time.Hour))
	m1 := runningVM(r, spec.Pools[1], "mbp", 1, now.Add(-time.Hour))
	r.Client = &fakeOrchardClient{workers: []orchard.Worker{mac("mbp", 4)}, vms: []orchard.VM{m0, m1}}
	r.Options.Load = &JobLoad{Waiting: map[string]int{"macos": 4}, Busy: map[string]bool{m0.Name: true, m1.Name: true}}
	plan, _ := r.Plan(context.Background())
	if len(plan.Creates) != 0 {
		t.Fatalf("Apple allows 2 macOS VMs per Mac, got %+v", plan.Creates)
	}
}

// The Studio's fleet: a fixed macOS VM and a Linux pool scaled to zero after sitting idle. A Linux
// job waiting brings one Linux VM back, beside the macOS one.
func TestScale_LinuxPoolAtZeroComesBackForAWaitingJob(t *testing.T) {
	now := time.Date(2026, 11, 21, 14, 0, 0, 0, time.UTC)
	spec := &Spec{Pools: []Pool{
		{Network: NetworkShared, Name: "linux", Image: "ghcr.io/gm2211/grove-linux-worker:latest", CPU: 4, Memory: 8192, MinPerWorker: intp(0), MaxPerWorker: intp(2)},
		{Network: NetworkShared, Name: "macos", Image: "m", CPU: 4, Memory: 8192, PerWorker: 1},
	}}
	r := &Reconciler{Spec: spec, Options: Options{Now: func() time.Time { return now }}}
	macVM := runningVM(r, spec.Pools[1], "studio", 0, now.Add(-7*time.Hour))
	r.Client = &fakeOrchardClient{workers: []orchard.Worker{mac("studio", 2)}, vms: []orchard.VM{macVM}}

	// Idle: nothing to do, the pool stays at zero.
	r.Options.Load = &JobLoad{Waiting: map[string]int{}, Busy: map[string]bool{macVM.Name: false}}
	if plan, _ := r.Plan(context.Background()); !plan.Empty() {
		t.Fatalf("idle fleet plan = %+v", plan)
	}

	r.Options.Load = &JobLoad{Waiting: map[string]int{"linux": 1}, Busy: map[string]bool{macVM.Name: false}}
	plan, err := r.Plan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Creates) != 1 || plan.Creates[0].Pool != "linux" || plan.Creates[0].Worker != "studio" || len(plan.Deletes) != 0 {
		t.Fatalf("want one Linux VM on studio and the macOS VM kept, got creates=%+v deletes=%+v", plan.Creates, plan.Deletes)
	}
}

// A VM with no ready Nomad node takes no job, so it must not hold its pool above the minimum
// forever: it counts as idle from the end of its BootGrace.
func TestScale_UnjoinedVMScaledDown(t *testing.T) {
	now := time.Date(2026, 12, 16, 4, 0, 0, 0, time.UTC)
	spec := elasticSpec()
	r := &Reconciler{Spec: spec, Options: Options{Now: func() time.Time { return now }}}
	vm := runningVM(r, spec.Pools[0], "studio", 0, now.Add(-43*time.Hour))
	r.Client = &fakeOrchardClient{workers: []orchard.Worker{mac("studio", 2)}, vms: []orchard.VM{vm}}
	r.Options.Load = &JobLoad{Busy: map[string]bool{}, IdleSince: map[string]time.Time{}}

	plan, _ := r.Plan(context.Background())
	if len(plan.Deletes) != 1 || plan.Deletes[0].Name != vm.Name || !strings.HasPrefix(plan.Deletes[0].Reason, "scale down: idle for ") {
		t.Fatalf("want the never-joined VM removed, got %+v", plan.Deletes)
	}

	// Still inside BootGrace + IdleTimeout: it may yet join.
	r.Client.(*fakeOrchardClient).vms[0].CreatedAt = now.Add(-BootGrace - IdleTimeout + time.Minute)
	if plan, _ := r.Plan(context.Background()); len(plan.Deletes) != 0 {
		t.Fatalf("a VM %s old must get its chance to join, got %+v", BootGrace+IdleTimeout-time.Minute, plan.Deletes)
	}

	// Orchard hasn't started it, or doesn't say when it was made: never counts.
	r.Client.(*fakeOrchardClient).vms[0].CreatedAt = now.Add(-43 * time.Hour)
	r.Client.(*fakeOrchardClient).vms[0].Status = "pending"
	if plan, _ := r.Plan(context.Background()); len(plan.Deletes) != 0 {
		t.Fatalf("a pending VM is not idle, got %+v", plan.Deletes)
	}
	r.Client.(*fakeOrchardClient).vms[0].Status = "running"
	r.Client.(*fakeOrchardClient).vms[0].CreatedAt = time.Time{}
	if plan, _ := r.Plan(context.Background()); len(plan.Deletes) != 0 {
		t.Fatalf("a VM with no creation time is not idle, got %+v", plan.Deletes)
	}

	// A node that went down under a job reports busy (nomad.NodeLoads): kept.
	r.Client.(*fakeOrchardClient).vms[0].CreatedAt = now.Add(-43 * time.Hour)
	r.Options.Load.Busy[vm.Name] = true
	if plan, _ := r.Plan(context.Background()); len(plan.Deletes) != 0 {
		t.Fatalf("a busy VM is never scaled down, got %+v", plan.Deletes)
	}

	// Waiting jobs: no scale-down at all.
	delete(r.Options.Load.Busy, vm.Name)
	r.Options.Load.Waiting = map[string]int{"linux": 1}
	if plan, _ := r.Plan(context.Background()); len(plan.Deletes) != 0 {
		t.Fatalf("with jobs waiting nothing is scaled down, got %+v", plan.Deletes)
	}
}

// The macOS pool scales to zero like Linux once it's elastic.
func TestScale_MacOSUnjoinedAndIdleScaledDown(t *testing.T) {
	now := time.Date(2026, 12, 16, 4, 0, 0, 0, time.UTC)
	spec := elasticSpec()
	r := &Reconciler{Spec: spec, Options: Options{Now: func() time.Time { return now }}}
	vm := runningVM(r, spec.Pools[1], "studio", 0, now.Add(-2*time.Hour))
	r.Client = &fakeOrchardClient{workers: []orchard.Worker{mac("studio", 2)}, vms: []orchard.VM{vm}}
	r.Options.Load = &JobLoad{Busy: map[string]bool{vm.Name: false}, IdleSince: map[string]time.Time{vm.Name: now.Add(-16 * time.Minute)}}
	plan, _ := r.Plan(context.Background())
	if len(plan.Deletes) != 1 || plan.Deletes[0].Name != vm.Name {
		t.Fatalf("want the idle macOS VM removed, got %+v", plan.Deletes)
	}
}

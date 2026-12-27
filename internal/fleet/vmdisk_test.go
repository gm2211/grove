package fleet

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/gm2211/grove/internal/orchard"
)

// 2026-12-27: the Studio's macOS VM grew from about 30 GB to 85 GB over a day of jobs and filled
// the Mac's disk; only the end of its run gave the space back. Plan now rebuilds an idle VM that
// holds more than its pool allows, and never one under a job.
func TestPlan_RebuildsAnIdleVMThatOutgrewItsDisk(t *testing.T) {
	pool := basePool()
	pool.RecycleDiskGiB = 60
	now := time.Date(2026, 12, 27, 6, 0, 0, 0, time.UTC)
	disks := map[string]int{}
	r := &Reconciler{Spec: &Spec{Pools: []Pool{pool}}, Options: Options{Now: func() time.Time { return now },
		VMDisks: VMDisksFunc(func(worker, vm string) (int, bool) {
			gb, ok := disks[worker+"/"+vm]
			return gb, ok
		})}}
	name := VMName(pool.Name, "mac1", 0)
	vm := existingFrom(r.vmSpec(pool, testWorker("mac1"), name))
	vm.Status = "running"
	r.Client = &fakeOrchardClient{workers: []orchard.Worker{onlineWorker("mac1")}, vms: []orchard.VM{vm}}
	plan := func() Plan {
		t.Helper()
		p, err := r.Plan(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	r.Options.Load = &JobLoad{Busy: map[string]bool{name: false}}

	if p := plan(); !p.Empty() {
		t.Fatalf("a VM whose worker said nothing of its disk is left alone: %+v", p)
	}
	disks["mac1/"+name] = 59
	if p := plan(); !p.Empty() {
		t.Fatalf("a VM under the limit is left alone: %+v", p)
	}
	disks["mac2/"+name] = 90
	if p := plan(); !p.Empty() {
		t.Fatalf("another worker's report says nothing about this VM: %+v", p)
	}
	disks["mac1/"+name] = 85
	r.Options.Load = &JobLoad{Busy: map[string]bool{name: true}}
	if p := plan(); !p.Empty() {
		t.Fatalf("a VM running a job is never deleted under it: %+v", p)
	}
	r.Options.Load = nil
	if p := plan(); !p.Empty() {
		t.Fatalf("a tick that can't tell which VMs are busy deletes nothing: %+v", p)
	}
	r.Options.Load = &JobLoad{Busy: map[string]bool{name: false}}
	p := plan()
	if len(p.Deletes) != 1 || len(p.Creates) != 1 || p.Deletes[0].Name != name {
		t.Fatalf("want the idle VM that outgrew its disk rebuilt, got %+v", p)
	}
	if !strings.Contains(p.Deletes[0].Reason, "85 GB") || !strings.Contains(p.Deletes[0].Reason, "60 GB") {
		t.Errorf("delete reason = %q, want the size and the limit", p.Deletes[0].Reason)
	}
}

func TestRecycleDiskGiB_DefaultsToMacOSOnly(t *testing.T) {
	for _, c := range []struct {
		pool Pool
		want int
	}{
		{Pool{Name: MacOSPool}, DefaultMacOSRecycleDiskGiB},
		{Pool{Name: "linux"}, 0},
		{Pool{Name: "linux", RecycleDiskGiB: 40}, 40},
		{Pool{Name: MacOSPool, RecycleDiskGiB: -1}, 0},
	} {
		if got := c.pool.recycleDiskGiB(); got != c.want {
			t.Errorf("%+v: limit %d, want %d", c.pool, got, c.want)
		}
	}
}

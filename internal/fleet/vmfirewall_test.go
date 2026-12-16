package fleet

import (
	"context"
	"strings"
	"testing"

	"github.com/gm2211/grove/internal/orchard"
)

// A shared VM's second wall is its Mac's pf anchor: the one that still stands when a job becomes
// root in the VM. A worker that reports none gets no shared VM, and the idle ones it has go; a VM
// running a job is left to finish, and a worker that has said nothing is not blocked.
func TestPlan_NoSharedVMOnAWorkerWithoutAVMFirewall(t *testing.T) {
	pool := basePool()
	fw := &VMFirewalls{}
	r := &Reconciler{Spec: &Spec{Pools: []Pool{pool}}, Options: Options{VMFirewalls: fw}}
	name := VMName(pool.Name, "mac1", 0)
	vm := existingFrom(r.vmSpec(pool, testWorker("mac1"), name))
	vm.Status = "running"
	client := &fakeOrchardClient{workers: []orchard.Worker{onlineWorker("mac1"), onlineWorker("mac2")}}
	r.Client = client
	plan := func() Plan {
		t.Helper()
		p, err := r.Plan(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		return p
	}

	if p := plan(); len(p.Creates) != 2 || len(p.Blocked) != 0 {
		t.Fatalf("no worker has reported, so both get a VM: %+v", p)
	}
	fw.Observe("mac1", VMFirewallLoaded)
	if p := plan(); len(p.Creates) != 2 || len(p.Blocked) != 0 {
		t.Fatalf("a loaded firewall blocks nothing: %+v", p)
	}

	if !fw.Observe("mac1", VMFirewallMissing) {
		t.Fatal("loaded to missing is a change")
	}
	p := plan()
	if len(p.Creates) != 1 || p.Creates[0].Worker != "mac2" {
		t.Fatalf("want a VM only on the worker with a firewall, got %+v", p.Creates)
	}
	if len(p.Blocked) != 1 || !strings.Contains(p.Blocked[0].Reason, "mac1 has no VM firewall") {
		t.Fatalf("want the pool reported blocked on mac1, got %+v", p.Blocked)
	}
	if len(p.Unmatched) != 0 {
		t.Fatalf("a blocked worker still matches the pool: %+v", p.Unmatched)
	}

	// Its existing VM: kept while the load is unknown or it runs a job, deleted once idle.
	client.vms = []orchard.VM{vm}
	if p := plan(); len(p.Deletes) != 0 {
		t.Fatalf("a tick that couldn't read the load deletes nothing: %+v", p.Deletes)
	}
	r.Options.Load = &JobLoad{Busy: map[string]bool{name: true}}
	if p := plan(); len(p.Deletes) != 0 {
		t.Fatalf("a VM running a job is never deleted under it: %+v", p.Deletes)
	}
	r.Options.Load = &JobLoad{Busy: map[string]bool{name: false}}
	p = plan()
	if len(p.Deletes) != 1 || p.Deletes[0].Name != name || !strings.Contains(p.Deletes[0].Reason, "no VM firewall") {
		t.Fatalf("want the idle VM deleted as unsafe, got %+v", p.Deletes)
	}
	for _, c := range p.Creates {
		if c.Worker == "mac1" {
			t.Fatalf("a VM was planned on the worker without a firewall: %+v", c)
		}
	}

	// A sealed pool is fenced by Softnet, not the Mac's anchor.
	sealed := basePool()
	sealed.Network = NetworkIsolated
	if why := r.vmFirewallBlock(sealed, "mac1"); why != "" {
		t.Errorf("a sealed pool was blocked: %q", why)
	}

	// The firewall comes back: the worker gets its VM again.
	fw.Observe("mac1", VMFirewallLoaded)
	client.vms = nil
	if p := plan(); len(p.Creates) != 2 || len(p.Blocked) != 0 {
		t.Fatalf("a worker whose firewall is back gets its VM: %+v", p)
	}
}

func TestVMFirewalls_IgnoresWhatItDoesNotKnow(t *testing.T) {
	var none *VMFirewalls
	if none.Observe("mac1", VMFirewallMissing) || none.State("mac1") != "" {
		t.Fatal("a nil store knows nothing")
	}
	fw := &VMFirewalls{}
	for _, state := range []string{"", "MISSING", "off", "loaded\n"} {
		if fw.Observe("mac1", state) {
			t.Errorf("state %q was recorded", state)
		}
	}
	if fw.Observe("", VMFirewallMissing) || fw.State("mac1") != "" {
		t.Fatal("an unnamed worker or an unknown state was recorded")
	}
}

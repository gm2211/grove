package fleet

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/gm2211/grove/internal/nomad"
	"github.com/gm2211/grove/internal/orchard"
)

// markingDrainer is a fake Nomad that drains, resumes and marks nodes in a fakeNodeList, the way
// the server does.
type markingDrainer struct {
	fakeDrainer
	nodes   *fakeNodeList
	now     func() time.Time
	resumed []string
}

func (d *markingDrainer) DrainNodeToReplace(ctx context.Context, id string, deadline time.Duration) error {
	for i := range d.nodes.nodes {
		if n := &d.nodes.nodes[i]; n.ID == id {
			n.Eligible, n.DrainReason, n.DrainStatus, n.DrainStartedAt = false, nomad.ReplaceDrain, "draining", d.now()
		}
	}
	return d.DrainNode(ctx, id, true, deadline)
}

func (d *markingDrainer) DrainNode(ctx context.Context, id string, enable bool, deadline time.Duration) error {
	if !enable {
		d.resumed = append(d.resumed, id)
		for i := range d.nodes.nodes {
			if d.nodes.nodes[i].ID == id {
				d.nodes.nodes[i].Eligible = true
			}
		}
	}
	return d.fakeDrainer.DrainNode(ctx, id, enable, deadline)
}

type replaceFixture struct {
	t       *testing.T
	r       *Reconciler
	client  *fakeOrchardClient
	nodes   *fakeNodeList
	drainer *markingDrainer
	now     time.Time
}

// newReplaceFixture is one VM of basePool on each of the macs, up to date and with a ready node.
func newReplaceFixture(t *testing.T, macs ...string) *replaceFixture {
	f := &replaceFixture{t: t, client: &fakeOrchardClient{}, nodes: &fakeNodeList{}, now: time.Date(2026, 12, 24, 14, 0, 0, 0, time.UTC)}
	now := func() time.Time { return f.now }
	f.drainer = &markingDrainer{nodes: f.nodes, now: now}
	f.r = &Reconciler{Client: f.client, Spec: &Spec{Pools: []Pool{basePool()}}, Options: Options{
		Nodes: f.nodes, NodeDrainer: f.drainer, Now: now,
		HoldWhenLoadUnknown: true, Replacements: &Replacements{},
	}}
	for _, mac := range macs {
		f.client.workers = append(f.client.workers, onlineWorker(mac))
		name := VMName("linux", mac, 0)
		vm := existingFrom(f.r.vmSpec(basePool(), testWorker(mac), name))
		vm.Status, vm.CreatedAt = "running", f.now.Add(-time.Hour)
		f.client.vms = append(f.client.vms, vm)
		f.nodes.nodes = append(f.nodes.nodes, nomad.NodeSummary{ID: "n-" + mac, Name: name, Status: "ready", NodePool: "linux", Eligible: true})
	}
	return f
}

func (f *replaceFixture) image(image string) { f.r.Spec.Pools[0].Image = image }

func (f *replaceFixture) busy(vms ...string) {
	busy := map[string]bool{}
	for _, n := range f.nodes.nodes {
		busy[n.Name] = false
	}
	for _, vm := range vms {
		busy[vm] = true
	}
	f.r.Options.Load = &JobLoad{Busy: busy}
}

// tick plans and applies once, and returns the plan.
func (f *replaceFixture) tick() Plan {
	f.t.Helper()
	f.client.created, f.client.deleted = nil, nil
	plan, err := f.r.Plan(context.Background())
	if err != nil {
		f.t.Fatal(err)
	}
	if err := f.r.Apply(context.Background(), plan); err != nil {
		f.t.Fatal(err)
	}
	return plan
}

const newImage = "ghcr.io/example/linux:next"

var (
	mac1VM = VMName("linux", "mac1", 0)
	mac2VM = VMName("linux", "mac2", 0)
)

func TestReplace_ABusyVMWaitsForItsJob(t *testing.T) {
	f := newReplaceFixture(t, "mac1", "mac2")
	f.image(newImage)
	f.busy(mac1VM)

	plan := f.tick()
	if strings.Join(f.client.deleted, ",") != mac2VM || len(f.client.created) != 1 || f.client.created[0].Name != mac2VM {
		t.Fatalf("only the idle VM is replaced at once: deleted %v, created %d", f.client.deleted, len(f.client.created))
	}
	if len(plan.Waiting) != 1 || plan.Waiting[0].Name != mac1VM || !strings.Contains(plan.Waiting[0].Reason, "image") {
		t.Fatalf("waiting %+v", plan.Waiting)
	}
	if got := f.r.Options.Replacements.Announce(plan.Waiting); len(got) != 1 {
		t.Fatalf("announced %+v", got)
	}
	drains := func() (n int) {
		for _, c := range f.drainer.calls {
			if c.id == "n-mac1" {
				if c.deadline != drainDeadline {
					t.Fatalf("deadline %v", c.deadline)
				}
				n++
			}
		}
		return n
	}
	for range 3 {
		f.now = f.now.Add(30 * time.Second)
		plan = f.tick()
		if len(plan.Waiting) != 1 || len(f.r.Options.Replacements.Announce(plan.Waiting)) != 0 {
			t.Fatalf("still waiting, announced once: %+v", plan.Waiting)
		}
	}
	// Drained once: draining again would push Nomad's deadline back every tick.
	if drains() != 1 {
		t.Fatalf("drained %d times", drains())
	}

	f.busy()
	f.tick()
	if !containsString(f.client.deleted, mac1VM) {
		t.Fatalf("the idle VM is replaced: deleted %v", f.client.deleted)
	}
}

func containsString(all []string, want string) bool {
	for _, s := range all {
		if s == want {
			return true
		}
	}
	return false
}

func TestReplace_UnreadableLoadWaits(t *testing.T) {
	f := newReplaceFixture(t, "mac1")
	f.image(newImage)
	plan := f.tick()
	if len(plan.Waiting) != 1 || len(f.client.deleted) != 0 || len(f.drainer.calls) != 0 {
		t.Fatalf("waiting %+v, deleted %v, drains %+v", plan.Waiting, f.client.deleted, f.drainer.calls)
	}
}

func TestReplace_OneOffRunWithoutALoad(t *testing.T) {
	f := newReplaceFixture(t, "mac1")
	f.image(newImage)
	f.r.Options.HoldWhenLoadUnknown = false
	f.r.Options.VMBusy = func(context.Context) (map[string]bool, error) { return nil, errors.New("nomad is away") }
	plan := f.tick()
	if len(f.client.deleted) != 1 || !strings.Contains(plan.Unchecked, "nomad is away") {
		t.Fatalf("deleted %v, unchecked %q", f.client.deleted, plan.Unchecked)
	}

	f.r.Options.VMBusy = func(context.Context) (map[string]bool, error) { return map[string]bool{mac1VM: true}, nil }
	if plan = f.tick(); len(plan.Waiting) != 1 || len(f.client.deleted) != 0 || plan.Unchecked != "" {
		t.Fatalf("with a readable load it waits: %+v", plan)
	}
}

func TestReplace_VMsThatCannotBeRunningAJobAreNotHeld(t *testing.T) {
	for name, tc := range map[string]func(*replaceFixture){
		"failed VM":        func(f *replaceFixture) { f.client.vms[0].Status = "failed" },
		"boot loop":        func(f *replaceFixture) { f.client.vms[0].RestartCount = BootLoopRestarts },
		"never joined":     func(f *replaceFixture) { f.nodes.nodes = nil; f.r.Options.Load = &JobLoad{Busy: map[string]bool{}} },
		"its node is down": func(f *replaceFixture) { f.nodes.nodes[0].Status = "down" },
	} {
		t.Run(name, func(t *testing.T) {
			f := newReplaceFixture(t, "mac1")
			f.image(newImage)
			f.busy(mac1VM)
			tc(f)
			if plan := f.tick(); len(plan.Waiting) != 0 || len(f.client.deleted) != 1 {
				t.Fatalf("waiting %+v, deleted %v", plan.Waiting, f.client.deleted)
			}
		})
	}
}

func TestReplace_ADisconnectedVMWaitsOnlyForTheGrace(t *testing.T) {
	f := newReplaceFixture(t, "mac1")
	f.image(newImage)
	f.busy(mac1VM)
	f.nodes.nodes[0].Status = "disconnected"
	if plan := f.tick(); len(plan.Waiting) != 1 || len(f.client.deleted) != 0 {
		t.Fatalf("a short drop must not cut the job off: %+v, deleted %v", plan.Waiting, f.client.deleted)
	}
	f.now = f.now.Add(disconnectedGrace)
	if f.tick(); len(f.client.deleted) != 1 {
		t.Fatalf("a VM out of reach for %v is replaced", disconnectedGrace)
	}
}

// Nomad stops what is left at the drain's deadline; a VM still busy well after that is replaced.
func TestReplace_WaitIsBounded(t *testing.T) {
	f := newReplaceFixture(t, "mac1")
	f.image(newImage)
	f.busy(mac1VM)
	f.tick()
	f.now = f.now.Add(drainDeadline + drainOverrun - time.Second)
	if f.tick(); len(f.client.deleted) != 0 {
		t.Fatalf("deleted too soon: %v", f.client.deleted)
	}
	f.now = f.now.Add(time.Second)
	if f.tick(); len(f.client.deleted) != 1 {
		t.Fatalf("still held after %v", drainDeadline+drainOverrun)
	}
}

func TestReplace_RevertedSpecMakesTheNodeEligibleAgain(t *testing.T) {
	f := newReplaceFixture(t, "mac1", "mac2", "mac3")
	old := f.r.Spec.Pools[0].Image
	// Drains grove didn't start to replace a VM: a snooze's, a roll call's.
	f.nodes.nodes[1].Eligible, f.nodes.nodes[1].DrainStatus = false, "complete"
	f.nodes.nodes[2].Eligible, f.nodes.nodes[2].DrainStatus = false, "draining"
	f.image(newImage)
	f.busy(mac1VM, mac2VM, VMName("linux", "mac3", 0))
	f.tick()

	// The control plane restarts: nothing is remembered but what Nomad holds.
	f.r.Options.Replacements = &Replacements{}
	f.image(old)
	plan := f.tick()
	if len(plan.Resume) != 1 || strings.Join(f.drainer.resumed, ",") != "n-mac1" {
		t.Fatalf("resume %+v, resumed %v", plan.Resume, f.drainer.resumed)
	}
	if plan = f.tick(); !plan.Empty() || len(plan.Waiting) != 0 {
		t.Fatalf("converged: %+v", plan)
	}
}

func TestReplace_SealedPoolIsUnchanged(t *testing.T) {
	pool := basePool()
	pool.Network = NetworkIsolated
	name := VMName(pool.Name, "mac1", 0)
	client := &fakeOrchardClient{
		workers: []orchard.Worker{onlineWorker("mac1")},
		vms:     []orchard.VM{{Name: name, Image: "old", Status: "running", Labels: map[string]string{LabelWorkerPin: "mac1"}}},
	}
	r := &Reconciler{Client: client, Spec: &Spec{Pools: []Pool{pool}}, Options: Options{HoldWhenLoadUnknown: true}}
	r.Options.Nodes, r.Options.NodeDrainer = &fakeNodeList{}, &markingDrainer{}
	plan, err := r.Plan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Deletes) != 1 || len(plan.Waiting) != 0 {
		t.Fatalf("plan %+v", plan)
	}
}

// Every way a VM stops being wanted waits for the job it runs: it is not only a changed spec.
func TestReplace_ARemovedVMWaitsForItsJob(t *testing.T) {
	for name, unwant := range map[string]func(f *replaceFixture){
		"paused or snoozed": func(f *replaceFixture) { f.client.workers[0].SchedulingPaused = true },
		"offline":           func(f *replaceFixture) { f.client.workers[0].Offline = true },
		"smaller perWorker": func(f *replaceFixture) { f.r.Spec.Pools[0].PerWorker = 0 },
		"changed selector":  func(f *replaceFixture) { f.r.Spec.Pools[0].WorkerSelector = map[string]string{"disk": "big"} },
		"removed pool":      func(f *replaceFixture) { f.r.Spec.Pools = nil },
	} {
		t.Run(name, func(t *testing.T) {
			f := newReplaceFixture(t, "mac1")
			f.busy(mac1VM)
			unwant(f)

			plan := f.tick()
			if len(f.client.deleted) != 0 || len(plan.Waiting) != 1 || plan.Waiting[0].Name != mac1VM {
				t.Fatalf("a busy VM waits: deleted %v, waiting %+v", f.client.deleted, plan.Waiting)
			}
			if f.nodes.nodes[0].Eligible || f.nodes.nodes[0].DrainReason != nomad.ReplaceDrain {
				t.Fatalf("its node is drained: %+v", f.nodes.nodes[0])
			}

			f.busy()
			f.tick()
			if strings.Join(f.client.deleted, ",") != mac1VM || len(f.client.created) != 0 {
				t.Fatalf("idle, it goes: deleted %v, created %d", f.client.deleted, len(f.client.created))
			}
		})
	}
}

func TestReplace_ARemovedVMsWaitIsBounded(t *testing.T) {
	f := newReplaceFixture(t, "mac1")
	f.busy(mac1VM)
	f.client.workers[0].SchedulingPaused = true
	f.tick()
	f.now = f.now.Add(drainDeadline + drainOverrun)
	if f.tick(); len(f.client.deleted) != 1 {
		t.Fatalf("still held after %v", drainDeadline+drainOverrun)
	}
}

// A snooze that ends, or is woken, while its VM still waits gives the node back.
func TestReplace_AResumedWorkersWaitingVMTakesJobsAgain(t *testing.T) {
	f := newReplaceFixture(t, "mac1")
	f.busy(mac1VM)
	f.client.workers[0].SchedulingPaused = true
	f.tick()
	f.client.workers[0].SchedulingPaused = false
	plan := f.tick()
	if len(plan.Resume) != 1 || !f.nodes.nodes[0].Eligible || len(f.client.deleted) != 0 {
		t.Fatalf("resume %+v, node %+v, deleted %v", plan.Resume, f.nodes.nodes[0], f.client.deleted)
	}
}

// A worker the fleet no longer sees (removed, or cut off by the emergency kill switch) can't be
// waited on, and neither can a VM deleted for safety.
func TestReplace_AVMOfAHiddenWorkerOrAnUnsafeOneGoesAtOnce(t *testing.T) {
	f := newReplaceFixture(t, "mac1")
	f.busy(mac1VM)
	f.client.workers = nil
	if plan := f.tick(); len(f.client.deleted) != 1 || len(plan.Waiting) != 0 {
		t.Fatalf("hidden worker: deleted %v, waiting %+v", f.client.deleted, plan.Waiting)
	}

	f = newReplaceFixture(t, "mac1")
	f.busy(mac1VM)
	f.r.Spec.Pools[0].OS = OSMacOS
	f.client.workers[0] = legacyWorker("mac1")
	if plan := f.tick(); len(f.client.deleted) != 1 || len(plan.Waiting) != 0 {
		t.Fatalf("unsafe host: deleted %v, waiting %+v", f.client.deleted, plan.Waiting)
	}
}

func (f *replaceFixture) ttl(ttl, age time.Duration) {
	f.r.Spec.Pools[0].TTL = Duration(ttl)
	for i := range f.client.vms {
		f.client.vms[i].TTL, f.client.vms[i].CreatedAt = ttl, f.now.Add(-age)
	}
}

func TestReplace_AVMNearItsTTLIsReplacedOnceIdle(t *testing.T) {
	f := newReplaceFixture(t, "mac1", "mac2")
	f.ttl(12*time.Hour, 10*time.Hour-time.Minute)
	f.busy(mac1VM)
	if plan := f.tick(); !plan.Empty() || len(plan.Waiting) != 0 {
		t.Fatalf("too early: %+v", plan)
	}

	f.now = f.now.Add(time.Minute)
	plan := f.tick()
	if strings.Join(f.client.deleted, ",") != mac2VM || len(f.client.created) != 1 {
		t.Fatalf("the idle one is replaced: deleted %v, created %d", f.client.deleted, len(f.client.created))
	}
	if len(plan.Waiting) != 1 || plan.Waiting[0].Name != mac1VM || !strings.Contains(plan.Waiting[0].Reason, "TTL") || f.nodes.nodes[0].Eligible {
		t.Fatalf("the busy one is drained: %+v, node %+v", plan.Waiting, f.nodes.nodes[0])
	}
	f.client.vms = f.client.vms[:1]

	f.client.workers = f.client.workers[:1]
	f.busy()
	f.tick()
	if strings.Join(f.client.deleted, ",") != mac1VM || len(f.client.created) != 1 {
		t.Fatalf("idle, it is replaced: deleted %v, created %d", f.client.deleted, len(f.client.created))
	}
}

// A TTL shorter than twice the drain deadline is replaced at half its life, not from birth.
func TestReplace_AShortTTLIsReplacedAtHalfItsLife(t *testing.T) {
	f := newReplaceFixture(t, "mac1")
	f.ttl(time.Hour, 30*time.Minute-time.Second)
	f.busy()
	if plan := f.tick(); !plan.Empty() {
		t.Fatalf("too early: %+v", plan)
	}
	f.now = f.now.Add(time.Second)
	if f.tick(); len(f.client.deleted) != 1 || len(f.client.created) != 1 {
		t.Fatalf("deleted %v, created %d", f.client.deleted, len(f.client.created))
	}
}

// Without knowing what runs, or a way to drain, the TTL stays with Orchard.
func TestReplace_TTLIsLeftToOrchardWhenBusyVMsCantBeTold(t *testing.T) {
	f := newReplaceFixture(t, "mac1")
	f.ttl(12*time.Hour, 11*time.Hour)
	f.r.Options.HoldWhenLoadUnknown = false
	if plan := f.tick(); !plan.Empty() || len(f.client.deleted) != 0 {
		t.Fatalf("unknown load: %+v", plan)
	}
	f.busy()
	f.r.Options.NodeDrainer = nil
	if plan := f.tick(); !plan.Empty() {
		t.Fatalf("no drainer: %+v", plan)
	}
	f.ttl(0, 100*time.Hour)
	f.r.Options.NodeDrainer = f.drainer
	if plan := f.tick(); !plan.Empty() {
		t.Fatalf("no TTL: %+v", plan)
	}
}

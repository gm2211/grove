package fleet

// A VM that is to be replaced or removed never goes under a job: one that no longer matches
// fleet.yaml, one no longer wanted (a paused or snoozed Mac, a smaller perWorker, a changed
// selector, a removed pool) and one nearing its TTL. Plan reports a busy one as waiting, Apply
// drains its Nomad node so nothing new lands there, and the first tick that sees it idle deletes it
// (and recreates it, when it is still wanted). The control plane has to do the waiting: the VM's
// shutdown script can't (see pollAllocsScript). VMs deleted for safety don't wait.
//
// The wait ends by itself: at drainDeadline Nomad stops what is still running on a draining node.
// A node grove can't reach never says its allocations stopped, so the wait has bounds of its own
// (waitsForJob).

import (
	"context"
	"sync"
	"time"

	"github.com/gm2211/grove/internal/nomad"
	"github.com/gm2211/grove/internal/orchard"
)

const (
	// disconnectedGrace is how long a busy VM whose Nomad node is disconnected still waits: longer
	// than dispatch.DefaultUnknownGrace, after which grove has given the job up and run it again.
	disconnectedGrace = 2 * time.Minute
	// drainOverrun is how long past drainDeadline a job may take to stop (its kill_timeout, at most
	// 10m) before the VM is replaced regardless.
	drainOverrun = 15 * time.Minute
)

// replaceDrainer is a NodeDrainer that can mark its drain as one made to replace a VM, so grove can
// tell it from every other drain and undo it (nomad.Client's DrainNodeToReplace).
type replaceDrainer interface {
	DrainNodeToReplace(ctx context.Context, nodeID string, deadline time.Duration) error
}

// PlannedWait is a VM that would be replaced or removed but is running a job.
type PlannedWait struct {
	Name   string
	Pool   string
	Worker string
	// Reason is why the VM is to go.
	Reason string
	// Drain lists the VM's Nomad nodes Apply still has to drain; empty once they are.
	Drain []string
}

// PlannedResume is a Nomad node drained to replace or remove its VM, which is wanted as it is
// again (the spec was changed back, or the worker resumed).
type PlannedResume struct {
	Name   string
	NodeID string
}

// Replacements is what the Reconciler remembers across ticks about waiting VMs, in memory only:
// which were already announced, and since when a busy one has been out of reach. The zero value is
// ready. A nil one announces every time and lets a disconnected VM wait up to drainDeadline.
type Replacements struct {
	mu        sync.Mutex
	announced map[string]bool
	lost      map[string]time.Time
}

// Announce returns the VMs of waiting not returned before, and forgets those no longer waiting.
func (s *Replacements) Announce(waiting []PlannedWait) []PlannedWait {
	if s == nil {
		return waiting
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := make(map[string]bool, len(waiting))
	var out []PlannedWait
	for _, w := range waiting {
		now[w.Name] = true
		if !s.announced[w.Name] {
			out = append(out, w)
		}
	}
	s.announced = now
	return out
}

// lostSince is when vm was first seen with no node in reach, recording now if this is the first.
func (s *Replacements) lostSince(vm string, now time.Time) time.Time {
	if s == nil {
		return now
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if since, ok := s.lost[vm]; ok {
		return since
	}
	if s.lost == nil {
		s.lost = map[string]time.Time{}
	}
	s.lost[vm] = now
	return now
}

func (s *Replacements) reached(vm string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.lost, vm)
}

// replacing is one Plan's view of Nomad, read when first needed.
type replacing struct {
	r *Reconciler

	read     bool
	nodes    map[string][]nomad.NodeSummary // by VM name
	nodesErr error

	busyRead bool
	busy     map[string]bool
	busyErr  error
}

// ttlReplaceLead is how long before a VM's TTL the control plane starts replacing it, so that a job
// on it has time to finish before Orchard recycles it: drainDeadline, or half of a shorter TTL (a
// VM must not be due from the moment it is made). Orchard's recycle at the TTL stays the backstop.
func ttlReplaceLead(ttl time.Duration) time.Duration {
	return min(drainDeadline, ttl/2)
}

func (p *replacing) nearTTL(vm orchard.VM) bool {
	return vm.TTL > 0 && !vm.CreatedAt.IsZero() && !p.r.Options.now().Before(vm.CreatedAt.Add(vm.TTL-ttlReplaceLead(vm.TTL)))
}

// ttlDue reports whether vm, up to date otherwise, is near enough its TTL to be replaced now. Only
// when grove can tell whether it is busy and drain it: else the TTL is left to Orchard and RollCall,
// since replacing early and blind would only cut a job off sooner. An unhealthy VM keeps to its
// retry wait.
func (p *replacing) ttlDue(ctx context.Context, vm orchard.VM) bool {
	if vm.Status != "running" || !p.nearTTL(vm) || !p.canDrain() {
		return false
	}
	if why, _ := p.r.unhealthyVMDue(vm); why != "" {
		return false
	}
	_, known, _ := p.load(ctx)
	return known || p.r.Options.HoldWhenLoadUnknown
}

// canDrain reports whether grove can drain a VM's node and later tell that drain from others.
// Without it a VM goes at once: nothing would stop new jobs landing on a waiting one.
func (p *replacing) canDrain() bool {
	_, marks := p.r.Options.NodeDrainer.(replaceDrainer)
	return marks && p.r.Options.Nodes != nil
}

func (p *replacing) nodesOf(ctx context.Context, vm string) ([]nomad.NodeSummary, error) {
	if !p.read {
		p.read = true
		var all []nomad.NodeSummary
		all, p.nodesErr = p.r.Options.Nodes.ListNodeSummaries(ctx)
		p.nodes = map[string][]nomad.NodeSummary{}
		for _, n := range all {
			p.nodes[n.Name] = append(p.nodes[n.Name], n)
		}
		if p.nodesErr != nil {
			p.r.Options.logger().Printf("fleet: can't list Nomad nodes; VMs that no longer match the spec wait: %v", p.nodesErr)
		}
	}
	return p.nodes[vm], p.nodesErr
}

// load is which VMs run a job: Options.Load's, else Options.VMBusy's. known is false when neither
// could say; err is set when one was asked and failed.
func (p *replacing) load(ctx context.Context) (busy map[string]bool, known bool, err error) {
	o := p.r.Options
	if o.Load != nil {
		return o.Load.Busy, true, nil
	}
	if o.VMBusy == nil {
		return nil, false, nil
	}
	if !p.busyRead {
		p.busyRead = true
		p.busy, p.busyErr = o.VMBusy(ctx)
	}
	return p.busy, p.busyErr == nil, p.busyErr
}

// waitsForJob reports whether vm, a shared pool's VM to be replaced or removed for reason, must wait for the
// job it runs. When it must, the VM is added to plan.Waiting; when grove can't tell and replaces it
// anyway, plan.Unchecked says so. When it need not wait, exc names the exception that lets it go
// busy or not (RemoveVM), or is NotExcepted when it goes only because it is idle.
func (p *replacing) waitsForJob(ctx context.Context, plan *Plan, pool, worker, reason string, vm orchard.VM) (bool, DeleteException) {
	r := p.r
	// Only a VM Orchard runs, and that isn't broken, can be running a job.
	if vm.Status != "running" {
		return false, ExceptDead
	}
	if why, _ := r.unhealthyVMDue(vm); why != "" {
		return false, ExceptDead
	}
	busy, known, err := p.load(ctx)
	if !known && !r.Options.HoldWhenLoadUnknown {
		plan.Unchecked = "can't tell which VMs are running a job, so VMs are replaced at once, even mid-job"
		if err != nil {
			plan.Unchecked += ": " + err.Error()
		}
		return false, ExceptUnchecked
	}
	if !p.canDrain() {
		// Nothing would keep new jobs off a waiting VM: it goes now if idle, and RemoveVM refuses
		// it while busy, so it goes on the first tick that sees it idle.
		return false, NotExcepted
	}
	wait := PlannedWait{Name: vm.Name, Pool: pool, Worker: worker, Reason: reason}
	nodes, err := p.nodesOf(ctx, vm.Name)
	if err != nil {
		plan.Waiting = append(plan.Waiting, wait)
		return true, NotExcepted
	}

	var reachable, disconnected bool
	var drained time.Time // when the latest drain to replace this VM started
	for _, n := range nodes {
		if n.DrainReason == nomad.ReplaceDrain && !n.Eligible && n.DrainStartedAt.After(drained) {
			drained = n.DrainStartedAt
		}
		switch n.Status {
		case "down":
			continue
		case "disconnected":
			disconnected = true
		default:
			reachable = true
		}
		if n.Eligible {
			wait.Drain = append(wait.Drain, n.ID)
		}
	}
	now := r.Options.now()
	// A node still to be drained starts a new deadline, so an older mark says nothing.
	if len(wait.Drain) == 0 && !drained.IsZero() && now.Sub(drained) >= drainDeadline+drainOverrun {
		return false, ExceptDrainDeadline
	}
	if known {
		switch {
		case !busy[vm.Name]:
			return false, NotExcepted
		case reachable:
			r.Options.Replacements.reached(vm.Name)
		case !disconnected: // every node is down, or gone: Nomad has given up on it
			return false, ExceptDrainDeadline
		case now.Sub(r.Options.Replacements.lostSince(vm.Name, now)) >= disconnectedGrace:
			return false, ExceptDrainDeadline
		}
	} else {
		wait.Drain = nil // nothing is known to be running: leave the node as it is
	}
	plan.Waiting = append(plan.Waiting, wait)
	return true, NotExcepted
}

// resume adds to plan the nodes of vm, which is wanted and matches its spec, that are still
// ineligible from a drain made to replace or remove it. The mark lives in Nomad, so this holds across restarts. A drain anyone
// else started carries no mark and is never undone, nor one canceled with the node left ineligible,
// nor any on a VM nearing its TTL, which is to be replaced.
func (p *replacing) resume(ctx context.Context, plan *Plan, vm orchard.VM) {
	if !p.canDrain() {
		return
	}
	if p.nearTTL(vm) {
		return
	}
	nodes, err := p.nodesOf(ctx, vm.Name)
	if err != nil {
		return
	}
	for _, n := range nodes {
		if n.DrainReason == nomad.ReplaceDrain && !n.Eligible && n.DrainStatus != "canceled" && n.Status != "down" {
			plan.Resume = append(plan.Resume, PlannedResume{Name: vm.Name, NodeID: n.ID})
		}
	}
}

// drainAndResume carries out the plan's node changes. Best effort: the next tick tries again.
func (r *Reconciler) drainAndResume(ctx context.Context, plan Plan) {
	o := r.Options
	if d, ok := o.NodeDrainer.(replaceDrainer); ok {
		for _, w := range plan.Waiting {
			for _, id := range w.Drain {
				if err := d.DrainNodeToReplace(ctx, id, drainDeadline); err != nil {
					o.logger().Printf("fleet: draining %s before it goes: %v", w.Name, err)
				}
			}
		}
	}
	for _, n := range plan.Resume {
		if err := o.NodeDrainer.DrainNode(ctx, n.NodeID, false, 0); err != nil {
			o.logger().Printf("fleet: making %s take jobs again: %v", n.Name, err)
		}
	}
}

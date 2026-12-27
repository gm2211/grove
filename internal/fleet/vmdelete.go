package fleet

// The one way grove deletes an Orchard VM (F7 in openspec/specs/fleet/spec.md, vmDelete in
// spec/quint/fleet.qnt): no VM is deleted while an allocation on it is pending or running, whatever
// asks for the delete (a changed spec, a paused or snoozed Mac, a smaller perWorker, a changed
// selector, a removed pool, the TTL, the autoscaler, an operator), except for a named exception.
//
// RemoveVM is the only caller of an Orchard client's DeleteVM outside tests; .golangci.yml forbids
// every other call (forbidigo), so a new delete path has to come through here and say either what
// it knows about the VM's load or which exception it is.
//
// Behind the check sits a tripwire: when a delete with no exception goes ahead while Nomad still
// reports a live allocation on the VM, the busy view was wrong (as it was in #325 and #331). That is
// logged at error and listed as a fleet problem (ProblemDeletedUnderJob) on /fleet and the Map.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"sync"
	"time"
)

// DeleteException names why a VM may go although a job may be running on it. The zero value is
// none: the VM must be idle.
type DeleteException string

const (
	// NotExcepted: the VM goes only if the busy view shows it idle.
	NotExcepted DeleteException = ""
	// ExceptSafety: grove deletes the VM for safety (its Mac is unsafe or unfenced, its pool is
	// blocked, the roll call found a node it can't account for, it keeps losing jobs).
	ExceptSafety DeleteException = "safety"
	// ExceptCutoff: the VM's Mac was removed from the fleet or cut off (the emergency cutoff).
	ExceptCutoff DeleteException = "cutoff"
	// ExceptDrainDeadline: the VM was drained and the drain's deadline (and the job's time to stop)
	// has passed, or Nomad has given up on its node (down, or disconnected past the grace).
	ExceptDrainDeadline DeleteException = "drain-deadline"
	// ExceptDead: Orchard does not run the VM (failed, boot-looping, never booted), so no Nomad
	// client on it can be running a job.
	ExceptDead DeleteException = "dead"
	// ExceptSealed: a sealed VM, which holds no Nomad allocation, deleted by its own runner once
	// its one job is over, or swept by the reconciler (its shutdown script waits for its job).
	ExceptSealed DeleteException = "sealed"
	// ExceptOperator: an operator's own `grove vm delete <name>`.
	ExceptOperator DeleteException = "operator"
	// ExceptUnchecked: a one-off `grove fleet apply` that could not tell which VMs are busy and
	// says so (Plan.Unchecked), or a fleet without Nomad to ask.
	ExceptUnchecked DeleteException = "unchecked"
)

// BusyView is what the caller knows about which VMs run a job: Busy[name] is true while one is
// running or pending on the VM (nomad's VMLoads). Known is false when nobody could say.
type BusyView struct {
	Known bool
	Busy  map[string]bool
}

// Idle reports whether the view shows vm idle.
func (v BusyView) Idle(vm string) bool { return v.Known && !v.Busy[vm] }

// VMRemoval is one VM to delete.
type VMRemoval struct {
	Name   string
	Reason string
	// Exception, when set, lets the VM go whatever the busy view says.
	Exception DeleteException
	// Busy is the caller's view of which VMs run a job, read for this decision.
	Busy BusyView
}

// ErrVMBusy is RemoveVM refusing a VM the busy view does not show idle.
var ErrVMBusy = errors.New("refused to delete a VM that may be running a job")

// VMDeleter is the Orchard call RemoveVM makes (orchard.Client has it).
type VMDeleter interface {
	DeleteVM(ctx context.Context, name string) error
}

// LiveAllocs counts, for the tripwire, the allocations Nomad reports pending or running on the
// nodes of a VM (nomad.Client's LiveAllocs).
type LiveAllocs interface {
	LiveAllocs(ctx context.Context, vm string) (int, error)
}

// Remover is what RemoveVM needs. Allocs is optional: without it there is no tripwire.
type Remover struct {
	Orchard VMDeleter
	Allocs  LiveAllocs
	// Log defaults to slog.Default().
	Log *slog.Logger
}

// RemoveVM deletes one VM through Orchard if the busy view shows it idle or it names an exception,
// and refuses (ErrVMBusy) otherwise.
func RemoveVM(ctx context.Context, d Remover, v VMRemoval) error {
	log := d.Log
	if log == nil {
		log = slog.Default()
	}
	if v.Exception == NotExcepted && !v.Busy.Idle(v.Name) {
		why := "it is running a job"
		if !v.Busy.Known {
			why = "nothing could tell whether it is running a job"
		}
		return fmt.Errorf("%w: %s (%s): %s", ErrVMBusy, v.Name, v.Reason, why)
	}
	if v.Exception == NotExcepted && d.Allocs != nil {
		if n, err := d.Allocs.LiveAllocs(ctx, v.Name); err != nil {
			log.Warn("fleet: tripwire could not ask Nomad about the VM it deletes", "vm", v.Name, "err", err)
		} else if n > 0 {
			trip(log, v, n)
		}
	}
	if v.Exception != NotExcepted {
		log.Debug("fleet: deleting a VM under a named exception", "vm", v.Name, "exception", string(v.Exception), "reason", v.Reason)
	}
	return d.Orchard.DeleteVM(ctx, v.Name)
}

// NomadLiveAllocs adapts a Nomad client to LiveAllocs, or returns nil when it can't count.
func NomadLiveAllocs(c any) LiveAllocs {
	if l, ok := c.(LiveAllocs); ok {
		return l
	}
	return nil
}

// ProblemDeletedUnderJob: the tripwire saw a VM deleted, with no exception, while Nomad still
// reported a live allocation on it. Grove's busy view was wrong; the job was cut off.
const ProblemDeletedUnderJob = "deleted-under-job"

// tripwireKeep is how long a tripwire problem stays listed.
const tripwireKeep = 24 * time.Hour

type tripRecord struct {
	vm, reason string
	allocs     int
	at         time.Time
}

var tripwire struct {
	mu    sync.Mutex
	count int
	trips []tripRecord
	now   func() time.Time
}

func trip(log *slog.Logger, v VMRemoval, n int) {
	tripwire.mu.Lock()
	now := time.Now()
	if tripwire.now != nil {
		now = tripwire.now()
	}
	tripwire.count++
	tripwire.trips = append(tripwire.trips, tripRecord{vm: v.Name, reason: v.Reason, allocs: n, at: now})
	tripwire.mu.Unlock()
	log.Error("fleet: TRIPWIRE: deleting a VM Nomad still reports a live allocation on; the busy view said it was idle",
		"vm", v.Name, "reason", v.Reason, "allocations", n)
}

// TripwireCount is how many times the tripwire has fired since the process started.
func TripwireCount() int {
	tripwire.mu.Lock()
	defer tripwire.mu.Unlock()
	return tripwire.count
}

// TripwireProblems lists the tripwire's firings of the last day as fleet problems, newest first.
func TripwireProblems(now time.Time) []Problem {
	tripwire.mu.Lock()
	defer tripwire.mu.Unlock()
	kept := tripwire.trips[:0]
	for _, t := range tripwire.trips {
		if now.Sub(t.at) < tripwireKeep {
			kept = append(kept, t)
		}
	}
	tripwire.trips = kept
	out := make([]Problem, 0, len(kept))
	for _, t := range kept {
		pool, worker, _, _ := ParseVMName(t.vm)
		out = append(out, Problem{Kind: ProblemDeletedUnderJob, VM: t.vm, Pool: pool, Worker: worker, Since: t.at,
			Detail: fmt.Sprintf("deleted (%s) while Nomad still reported %d live allocation(s) on it: grove took it for idle, and the job was cut off", t.reason, t.allocs)})
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Since.After(out[j].Since) })
	return out
}

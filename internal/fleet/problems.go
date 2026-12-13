package fleet

import (
	"fmt"
	"sort"
	"time"

	"github.com/gm2211/grove/internal/nomad"
	"github.com/gm2211/grove/internal/orchard"
)

// Problem kinds, as the API and the UI name them.
const (
	// ProblemNeedsUnlock: a macOS VM can't boot because its worker user's login keychain is locked
	// (NeedsLoginSession). Someone must log that user in, or unlock the keychain for the worker.
	ProblemNeedsUnlock = "needs-unlock"
	// ProblemBootLoop: Orchard keeps restarting the VM (BootLoopRestarts or more).
	ProblemBootLoop = "boot-loop"
	// ProblemImageUnavailable: the worker could not get the VM's image (ImageUnavailable): it was
	// never pushed or was deleted, or the registry login doesn't cover it.
	ProblemImageUnavailable = "image-unavailable"
	// ProblemFailed: the VM failed for another reason and waits for the reconciler to rebuild it.
	ProblemFailed = "failed"
	// ProblemNotJoined: the VM has run for NotJoinedAfter with no ready Nomad node of its name, so
	// it takes no job.
	ProblemNotJoined = "not-joined"
	// ProblemWorkerOffline: a worker Mac has sent no heartbeat for WorkerOfflineAfter and nobody
	// snoozed it, so its pools have been short of it that long without anyone saying so.
	ProblemWorkerOffline = "worker-offline"
)

// WorkerOfflineAfter is how long a worker may be offline, not snoozed, before it is a problem:
// long enough to ride out a night asleep or a reboot, short enough that a Mac left unplugged is
// noticed the next day.
const WorkerOfflineAfter = 24 * time.Hour

// NotJoinedAfter is how long a running VM may go without a ready Nomad node before it counts as
// stuck: a healthy one boots, enrols and registers well within it.
const NotJoinedAfter = 5 * time.Minute

// Problem is one VM that can't take jobs, or one worker that has been gone too long
// (ProblemWorkerOffline, VM empty), and why, for an operator to see at a glance.
type Problem struct {
	Kind   string `json:"kind"`
	VM     string `json:"vm"`
	Pool   string `json:"pool,omitempty"`
	Worker string `json:"worker,omitempty"`
	// Account is the account the worker runs as, as its broker last reported it ("" when unknown):
	// whose login keychain a needs-unlock VM waits for.
	Account  string    `json:"account,omitempty"`
	Restarts uint64    `json:"restarts,omitempty"`
	Since    time.Time `json:"since,omitempty"`
	Detail   string    `json:"detail"`
	// Reason, on a not-joined problem, is the last Nomad error the enrolment saw for the VM (also
	// appended to Detail), kept apart so a CLI can word it.
	Reason string `json:"reason,omitempty"`
	// Grove, on a not-joined problem, is the grove version the worker reported ("" when it
	// reports none: older than 0.1.76). Fix is the one-line command to run on that Mac. Both are
	// set only by the control plane's /fleet, so a Fix of "" means the version isn't known here.
	Grove string `json:"grove,omitempty"`
	Fix   string `json:"fix,omitempty"`
}

// Problems lists the VMs in vms that can't take jobs, most urgent kind first, then by VM name. A
// VM shows up once, under the first kind that applies: needs-unlock, boot-loop, image-unavailable, failed,
// not-joined.
func Problems(vms []orchard.VM, nodes []nomad.Node, now time.Time) []Problem {
	ready := map[string]bool{}
	for _, n := range nodes {
		if n.Status == "ready" {
			ready[n.Name] = true
		}
	}
	var out []Problem
	for _, vm := range vms {
		pool, host := PoolAndHost(vm)
		worker := vm.Worker
		if worker == "" {
			worker = host
		}
		p := Problem{VM: vm.Name, Pool: pool, Worker: worker, Restarts: vm.RestartCount, Since: vm.CreatedAt}
		switch {
		case NeedsLoginSession(vm.StatusMessage):
			p.Kind = ProblemNeedsUnlock
			p.Detail = loginSessionHint(worker)
		case vm.RestartCount >= BootLoopRestarts:
			p.Kind = ProblemBootLoop
			p.Detail = fmt.Sprintf("restarted %d times; it never stays up long enough to join Nomad", vm.RestartCount)
			if vm.StatusMessage != "" {
				p.Detail += " (last: " + vm.StatusMessage + ")"
			}
		case vm.Status == "failed" && ImageUnavailable(vm.StatusMessage):
			p.Kind = ProblemImageUnavailable
			p.Detail = "the worker can't get image " + vm.Image + ": " + vm.StatusMessage
		case vm.Status == "failed":
			p.Kind = ProblemFailed
			p.Detail = "failed"
			if vm.StatusMessage != "" {
				p.Detail += ": " + vm.StatusMessage
			}
		case vm.Status == "running" && !ready[vm.Name] && !vm.StartedAt.IsZero() && now.Sub(vm.StartedAt) >= NotJoinedAfter:
			p.Kind = ProblemNotJoined
			p.Since = vm.StartedAt
			p.Detail = fmt.Sprintf("running for %s with no ready Nomad node, so it takes no job", now.Sub(vm.StartedAt).Round(time.Minute))
		default:
			continue
		}
		out = append(out, p)
	}
	rank := map[string]int{ProblemNeedsUnlock: 0, ProblemBootLoop: 1, ProblemImageUnavailable: 2, ProblemFailed: 3, ProblemNotJoined: 4}
	sort.Slice(out, func(i, j int) bool {
		if rank[out[i].Kind] != rank[out[j].Kind] {
			return rank[out[i].Kind] < rank[out[j].Kind]
		}
		return out[i].VM < out[j].VM
	})
	return out
}

// WorkerProblems lists the workers that have been offline for WorkerOfflineAfter or longer and
// that snoozed doesn't cover, by name. A snooze is how an owner says "this Mac is away on
// purpose"; without one, a worker that stays gone is something to fix (bring it back, snooze it,
// or remove it), never a silent loss of capacity.
func WorkerProblems(workers []orchard.Worker, snoozed func(name string) bool, now time.Time) []Problem {
	var out []Problem
	for _, w := range workers {
		if !w.Offline || w.LastSeen.IsZero() || now.Sub(w.LastSeen) < WorkerOfflineAfter {
			continue
		}
		if snoozed != nil && snoozed(w.Name) {
			continue
		}
		out = append(out, Problem{
			Kind:   ProblemWorkerOffline,
			Worker: w.Name,
			Since:  w.LastSeen,
			Detail: fmt.Sprintf("offline for %s and not snoozed, so its pools run without it: bring it back, snooze it (grove worker snooze), or remove it (grove uninstall --role worker)",
				offlineFor(now.Sub(w.LastSeen))),
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Worker < out[j].Worker })
	return out
}

// offlineFor says a long duration in hours, or days and hours past two days ("201h" reads worse
// than "8d 9h").
func offlineFor(d time.Duration) string {
	h := int(d / time.Hour)
	if h < 48 {
		return fmt.Sprintf("%dh", h)
	}
	return fmt.Sprintf("%dd %dh", h/24, h%24)
}

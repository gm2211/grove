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
	// ProblemJobCheckFailed: the control plane's own test job has not run on a worker Mac for
	// half an hour or more (nomadprobe.Watch), whatever its VMs look like from outside.
	ProblemJobCheckFailed = "job-check-failed"
	// ProblemWentBack: a worker Mac left a grove version on which no job ran, so that version is
	// held back from the whole fleet until a newer release.
	ProblemWentBack = "went-back"
	// ProblemOverloaded: a worker's Mac has too much to do, so grove holds back from it (HostLoads).
	ProblemOverloaded = "overloaded"
)

// A worker Mac's login keychain, as its wrapper last saw it in the worker daemon's session and its
// broker reported it (server.GroveReport.Keychain). macOS VMs boot only while it is unlocked.
const (
	KeychainUnlocked     = "unlocked"
	KeychainLocked       = "locked"
	KeychainUnlockFailed = "unlock-failed" // the last password typed into the panel did not unlock it
)

// KeychainProblem is the needs-unlock problem of a worker whose broker reports its login keychain
// locked (state, one of the Keychain words), with no VM named: the Map then offers Unlock keychain
// before, not only after, a macOS VM fails on it. ok is false for an unlocked or unknown state.
func KeychainProblem(worker, state string) (Problem, bool) {
	p := Problem{Kind: ProblemNeedsUnlock, Worker: worker}
	switch state {
	case KeychainLocked:
		p.Detail = "the login keychain of the worker user on " + worker + " is locked, so its macOS VMs can't boot; unlock it here, or log that user in"
	case KeychainUnlockFailed:
		p.Detail = "the password last typed in did not unlock the login keychain of the worker user on " + worker + "; try again, or log that user in"
	default:
		return Problem{}, false
	}
	return p, true
}

// WorkerOfflineAfter is how long a worker may be offline, not snoozed, before it is a problem:
// long enough to ride out a night asleep or a reboot, short enough that a Mac left unplugged is
// noticed the next day.
const WorkerOfflineAfter = 24 * time.Hour

// NotJoinedAfter is how long a running VM may go without a ready Nomad node before it counts as
// stuck: a healthy one boots, enrols and registers well within it.
const NotJoinedAfter = 5 * time.Minute

// Problem is one VM that can't take jobs, or one worker that has been gone too long
// (ProblemWorkerOffline, VM empty) or runs no job (ProblemJobCheckFailed, VM empty), and why, for an operator to see at a glance.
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

// HeldProblems lists the pools a worker is kept off because it can't get their image (missing, the
// reconciler's Plan.ImageMissing), as the problem of the VM it has no room to make. The reconciler
// deletes the failed VM when it starts the hold, so without this the problem left the list while
// the worker still ran nothing. A VM listed already explains itself and isn't repeated.
func HeldProblems(missing []ImageMissing, vms []orchard.VM) []Problem {
	exists := map[string]bool{}
	for _, vm := range vms {
		exists[vm.Name] = true
	}
	var out []Problem
	for _, m := range missing {
		name := VMName(m.Pool, m.Worker, 0)
		if exists[name] {
			continue
		}
		out = append(out, Problem{
			Kind: ProblemImageUnavailable, VM: name, Pool: m.Pool, Worker: m.Worker, Since: m.Since,
			Detail: fmt.Sprintf("the worker can't get image %s: %s; next try at %s", m.Image, m.Reason, m.RetryAt.UTC().Format(time.RFC3339)),
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].VM < out[j].VM })
	return out
}

// UsableSlots is how many of a worker's VM slots grove can fill: none while it is kept off a pool
// for its image (missing) and runs no VM at all, so nobody counts on room that isn't there. One
// running VM shows the worker can make them, and the slots count in full again.
func UsableSlots(worker string, slots int, missing []ImageMissing, vms []orchard.VM) int {
	held := false
	for _, m := range missing {
		held = held || m.Worker == worker
	}
	if !held {
		return slots
	}
	for _, vm := range vms {
		if _, host := PoolAndHost(vm); vm.Status == "running" && (vm.Worker == worker || host == worker) {
			return slots
		}
	}
	return 0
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

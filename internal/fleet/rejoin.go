package fleet

import (
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/gm2211/grove/internal/orchard"
)

// RejoinMinInterval is how often one worker may ask for its not-joined VMs to be rebuilt.
const RejoinMinInterval = 10 * time.Minute

// RejoinAnswer is the control plane's answer to a worker's request to rebuild its not-joined VMs
// (the Grove-Worker-Request header on the broker poll). ID echoes the request; Accepted says the
// VMs named are queued, each rebuilt once and only while idle; Note says why not.
type RejoinAnswer struct {
	ID       string   `json:"id"`
	Accepted bool     `json:"accepted"`
	VMs      []string `json:"vms,omitempty"`
	Note     string   `json:"note,omitempty"`
}

// RejoinRequests remembers, per worker, the not-joined VMs it asked to have rebuilt and when. The
// reconciler (rejoinRebuild) rebuilds each such VM that is idle and booted before the request, so
// a VM is rebuilt once per request and a replacement is never touched. In memory only; the zero
// value is ready and a nil *RejoinRequests knows nothing.
type RejoinRequests struct {
	mu   sync.Mutex
	last map[string]time.Time
	snap map[string]rejoinSnapshot
}

type rejoinSnapshot struct {
	at  time.Time
	vms map[string]bool
}

// Observe records worker's request at now for the VMs named (the not-joined ones the control plane
// listed for it). It reports false, recording nothing, when the worker asked less than
// RejoinMinInterval ago or names no VM.
func (r *RejoinRequests) Observe(worker string, vms []string, now time.Time) bool {
	if r == nil || worker == "" || len(vms) == 0 {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if last, ok := r.last[worker]; ok && now.Sub(last) < RejoinMinInterval {
		return false
	}
	if r.last == nil {
		r.last = map[string]time.Time{}
		r.snap = map[string]rejoinSnapshot{}
	}
	set := make(map[string]bool, len(vms))
	for _, n := range vms {
		set[n] = true
	}
	r.last[worker] = now
	r.snap[worker] = rejoinSnapshot{at: now, vms: set}
	return true
}

// Requested returns when worker's current request was made, if vm is in its snapshot.
func (r *RejoinRequests) Requested(worker, vm string) (time.Time, bool) {
	if r == nil {
		return time.Time{}, false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	s, ok := r.snap[worker]
	if !ok || !s.vms[vm] {
		return time.Time{}, false
	}
	return s.at, true
}

// Names lists the VMs of worker's current request, sorted.
func (r *RejoinRequests) Names(worker string) []string {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []string
	for n := range r.snap[worker].vms {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// rejoinRebuild says why vm, a VM of a shared pool on worker, must be rebuilt because the worker
// asked for its not-joined VMs to be rebuilt, or "" when it needn't. Only a VM in the request's
// snapshot that booted before it (so a replacement is left alone: once only), is never one of a
// sealed pool, and is idle on a tick that could read the load.
func (r *Reconciler) rejoinRebuild(pool Pool, worker string, vm orchard.VM) string {
	if pool.Isolated() || vm.CreatedAt.IsZero() {
		return ""
	}
	at, ok := r.Options.Rejoins.Requested(worker, vm.Name)
	if !ok || !vm.CreatedAt.Before(at) {
		return ""
	}
	if r.Options.Load == nil || r.Options.Load.Busy[vm.Name] {
		return ""
	}
	return fmt.Sprintf("never joined Nomad: booted %s, %s asked for it to be rebuilt at %s",
		vm.CreatedAt.UTC().Format(time.RFC3339), worker, at.UTC().Format(time.RFC3339))
}

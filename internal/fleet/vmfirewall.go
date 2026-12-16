package fleet

import (
	"fmt"
	"sync"

	"github.com/gm2211/grove/internal/orchard"
)

// What a worker Mac says about its VM firewall (internal/install hostfirewall.go: the pf anchor
// that keeps a VM, whatever its root does, off the Mac's other ports, the LAN and the tailnet).
const (
	VMFirewallLoaded  = "loaded"
	VMFirewallMissing = "missing"
)

// VMFirewalls remembers, per worker, whether the Mac's VM firewall is loaded. A shared pool's job
// is held inside its VM by the guest's own fence; the Mac's firewall is the second wall, the one
// that still stands when a job becomes root in the VM. A worker that says it has none (a rootless
// install, an anchor that failed to load) gets no shared VM: see vmFirewallBlock.
//
// The worker's broker reports the state on each sync (GET /broker/entries, a header; see
// internal/server); only a broker credential bound to its machine is listened to. In memory only:
// after a restart the next sync, seconds later, reports it again. A worker that has said nothing
// (an older grove, a control plane that just started) is not blocked: its grove updates itself and
// then reports. The zero value is ready; a nil *VMFirewalls knows nothing.
type VMFirewalls struct {
	mu    sync.Mutex
	state map[string]string
}

// Observe records worker's report and says whether it changed what was known. Anything but the
// two known states is ignored.
func (f *VMFirewalls) Observe(worker, state string) bool {
	if f == nil || worker == "" || (state != VMFirewallLoaded && state != VMFirewallMissing) {
		return false
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.state == nil {
		f.state = map[string]string{}
	}
	if f.state[worker] == state {
		return false
	}
	f.state[worker] = state
	return true
}

// State is worker's last report, or "" when it has made none.
func (f *VMFirewalls) State(worker string) string {
	if f == nil {
		return ""
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.state[worker]
}

// vmFirewallBlock is why a shared pool gets no VM on worker, or "" when it may have one. A sealed
// pool is not blocked: Softnet keeps its VMs off the host and every private network by itself, and
// a pool of GPU nodes has no VM.
func (r *Reconciler) vmFirewallBlock(pool Pool, worker string) string {
	if pool.Isolated() || pool.Nodes() || r.Options.VMFirewalls.State(worker) != VMFirewallMissing {
		return ""
	}
	return fmt.Sprintf("worker %s has no VM firewall loaded, so a job that became root in its VM would reach "+
		"that Mac's other ports, its LAN and the tailnet; run `grove doctor --fix` on it "+
		"(docs/OPERATIONS.md \"A worker with no VM firewall\")", worker)
}

// keepUnlessIdle keeps pool's VMs on worker that are running a job, and all of them on a tick
// that couldn't read the load: only a VM known to be idle is deleted for a missing firewall.
func (r *Reconciler) keepUnlessIdle(pool Pool, worker string, vms []orchard.VM, desired map[string]bool) {
	for _, vm := range vms {
		p, w, _, ok := ParseVMName(vm.Name)
		if ok && p == pool.Name && w == worker && vm.Labels[LabelWorkerPin] == worker &&
			(r.Options.Load == nil || r.Options.Load.Busy[vm.Name]) {
			desired[vm.Name] = true
		}
	}
}

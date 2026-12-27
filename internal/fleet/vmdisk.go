package fleet

import (
	"fmt"

	"github.com/gm2211/grove/internal/orchard"
)

// DefaultMacOSRecycleDiskGiB is where a macOS VM is rebuilt once idle. On 2026-12-27 the Studio's
// macOS VM started at about 30 GB and grew by about 40 GB over each day of jobs, to 85 GB, until
// the Mac's disk was full; a fresh VM gave back 64 GB.
const DefaultMacOSRecycleDiskGiB = 60

// VMDisks says how many GB of its worker Mac's disk a VM holds, as that worker's broker last
// reported it; ok is false when it has not said.
type VMDisks interface {
	DiskGB(worker, vm string) (gb int, ok bool)
}

// VMDisksFunc adapts a function to VMDisks.
type VMDisksFunc func(worker, vm string) (int, bool)

// DiskGB implements VMDisks.
func (f VMDisksFunc) DiskGB(worker, vm string) (int, bool) { return f(worker, vm) }

// recycleDiskGiB is p's limit, or 0 when it has none.
func (p Pool) recycleDiskGiB() int {
	switch {
	case p.RecycleDiskGiB > 0:
		return p.RecycleDiskGiB
	case p.RecycleDiskGiB < 0:
		return 0
	case p.MacOS():
		return DefaultMacOSRecycleDiskGiB
	}
	return 0
}

// diskFull says why an idle shared VM is rebuilt because it holds more of its Mac's disk than its
// pool allows, or "". A busy VM, or one the tick can't tell is idle, is never touched: its job
// goes on, and the VM is rebuilt once it is idle.
func (r *Reconciler) diskFull(pool Pool, worker string, vm orchard.VM) string {
	limit := pool.recycleDiskGiB()
	if limit == 0 || pool.Isolated() || r.Options.VMDisks == nil || vm.Status != "running" {
		return ""
	}
	gb, ok := r.Options.VMDisks.DiskGB(worker, vm.Name)
	if !ok || gb < limit {
		return ""
	}
	if r.Options.Load == nil || r.Options.Load.Busy[vm.Name] {
		return ""
	}
	return fmt.Sprintf("holds %d GB of %s's disk, past its pool's %d GB", gb, worker, limit)
}

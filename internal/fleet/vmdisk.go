package fleet

import (
	"fmt"
	"sync"
	"time"

	"github.com/gm2211/grove/internal/orchard"
)

// DefaultMacOSRecycleDiskGiB is how many GB a macOS VM may grow before it is rebuilt once idle. On
// 2026-12-27 the Studio's macOS VM started at about 30 GB and grew to 85 GB over a day of jobs,
// until the Mac's disk was full; a fresh VM gave back 64 GB.
//
// The limit is growth, never size: Tart reports a clone's allocated size, which counts the blocks
// it shares with its image, so a fresh VM of a large (Xcode) image already holds more than 60 GB.
// A size limit rebuilt such a VM on every idle tick (2026-12-27, grove 0.1.128).
const DefaultMacOSRecycleDiskGiB = 40

// diskSettle is how long a VM runs before its first disk reading counts. A worker's broker asks
// Tart at most every five minutes, and a rebuilt VM keeps its name, so a reading taken sooner can
// still be its predecessor's.
const diskSettle = 15 * time.Minute

// diskBaseKeep is how long a VM's first reading is kept after it was last asked about.
const diskBaseKeep = 24 * time.Hour

// VMDisks says how many GB of its worker Mac's disk a VM holds, as that worker's broker last
// reported it; ok is false when it has not said.
type VMDisks interface {
	DiskGB(worker, vm string) (gb int, ok bool)
}

// VMDisksFunc adapts a function to VMDisks.
type VMDisksFunc func(worker, vm string) (int, bool)

// DiskGB implements VMDisks.
func (f VMDisksFunc) DiskGB(worker, vm string) (int, bool) { return f(worker, vm) }

// VMDiskGrowth remembers each VM's first settled disk reading, so Plan can tell how much it grew.
// It lives across ticks (grove serve keeps one); after a restart a VM is measured again from what
// it holds then, which only delays its rebuild.
type VMDiskGrowth struct {
	Disks VMDisks

	mu   sync.Mutex
	base map[string]diskBase
}

type diskBase struct {
	gb   int
	seen time.Time
}

// Grown says how many GB vm grew since its first settled reading; ok is false while there is none.
func (g *VMDiskGrowth) Grown(worker string, vm orchard.VM, now time.Time) (grown int, ok bool) {
	if g == nil || g.Disks == nil {
		return 0, false
	}
	started := vm.StartedAt
	if started.IsZero() {
		started = vm.CreatedAt
	}
	if started.IsZero() || now.Sub(started) < diskSettle {
		return 0, false
	}
	gb, ok := g.Disks.DiskGB(worker, vm.Name)
	if !ok {
		return 0, false
	}
	key := worker + "/" + vm.Name + "/" + vm.UID + "/" + started.UTC().Format(time.RFC3339Nano)
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.base == nil {
		g.base = map[string]diskBase{}
	}
	for k, b := range g.base {
		if now.Sub(b.seen) > diskBaseKeep {
			delete(g.base, k)
		}
	}
	b, seen := g.base[key]
	if !seen || gb < b.gb {
		g.base[key] = diskBase{gb: gb, seen: now}
		return 0, true
	}
	b.seen = now
	g.base[key] = b
	return gb - b.gb, true
}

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

// diskFull says why an idle shared VM is rebuilt because it grew on its Mac's disk by more than its
// pool allows, or "". A busy VM, or one the tick can't tell is idle, is never touched: its job
// goes on, and the VM is rebuilt once it is idle.
func (r *Reconciler) diskFull(pool Pool, worker string, vm orchard.VM) string {
	limit := pool.recycleDiskGiB()
	if limit == 0 || pool.Isolated() || r.Options.VMDisks == nil || vm.Status != "running" {
		return ""
	}
	grown, ok := r.Options.VMDisks.Grown(worker, vm, r.Options.now())
	if !ok || grown < limit {
		return ""
	}
	if r.Options.Load == nil || r.Options.Load.Busy[vm.Name] {
		return ""
	}
	return fmt.Sprintf("grew by %d GB on %s's disk, past its pool's %d GB", grown, worker, limit)
}

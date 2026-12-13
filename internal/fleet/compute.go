package fleet

import (
	"sort"

	"github.com/gm2211/grove/internal/compute"
	"github.com/gm2211/grove/internal/orchard"
)

// ComputeOffers lists every place a GPU job can run: each GPU pool on each worker whose labels
// satisfy the pool's Selector, advertise a GPU of the pool's backend (compute.FromLabels) and have
// the memory for the pool's VM. A
// worker that is offline or paused is listed too, marked, because a job may wait for it. Usable
// memory is the GPU's share of the pool VM's memory on Apple silicon (compute.UnifiedUsable), or
// the card's own memory. Sorted by pool, then worker.
func (s *Spec) ComputeOffers(workers []orchard.Worker) []compute.Offer {
	if s == nil {
		return nil
	}
	var out []compute.Offer
	for _, p := range s.Pools {
		if p.GPU == nil || p.Isolated() {
			continue
		}
		for _, w := range workers {
			if !labelsContain(w.Labels, p.Selector()) {
				continue
			}
			gpu, ok := compute.FromLabels(w.Labels)
			if !ok || gpu.Backend != p.GPU.Backend {
				continue
			}
			if total := w.Resources["memory-mib"]; total > 0 && p.Memory > total {
				// The pool's VM can never be made on this Mac (autoscale's fits says the same).
				continue
			}
			usable := gpu.MemoryMiB
			if gpu.Unified {
				usable = compute.UnifiedUsable(int(p.Memory), gpu.MemoryMiB)
			}
			out = append(out, compute.Offer{
				Worker: w.Name, Pool: p.Name, GPU: gpu, UsableMemoryMiB: usable,
				Online: !w.Offline, Paused: w.SchedulingPaused,
			})
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Pool != out[j].Pool {
			return out[i].Pool < out[j].Pool
		}
		return out[i].Worker < out[j].Worker
	})
	return out
}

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
//
// GPU nodes (Pool.Nodes) are offered from what each node reported on its broker poll (nodes), under
// the node pool it was approved into.
func (s *Spec) ComputeOffers(workers []orchard.Worker, nodes []GPUNode) []compute.Offer {
	if s == nil {
		return nil
	}
	var out []compute.Offer
	for _, p := range s.Pools {
		if p.GPU == nil || p.Isolated() {
			continue
		}
		if p.Nodes() {
			for _, n := range nodes {
				if n.Pool != p.Name || n.GPU.Backend != p.GPU.Backend {
					continue
				}
				out = append(out, compute.Offer{Worker: n.Name, Pool: p.Name, GPU: n.GPU, UsableMemoryMiB: n.GPU.MemoryMiB, Online: n.Online, Paused: n.Paused})
			}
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

// GPUNode is a machine that joined as a GPU node, as the control plane last heard from it.
type GPUNode struct {
	Name string
	// Pool is the GPU node pool it was approved into.
	Pool string
	GPU  compute.GPU
	// Online is whether its broker polled recently.
	Online bool
	Paused bool
}

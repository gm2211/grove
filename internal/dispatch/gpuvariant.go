package dispatch

import (
	"context"
	"fmt"

	"github.com/gm2211/grove/internal/compute"
)

// gpuMemorySlackMiB is how far under a card's reported memory a variant's floor sits, so that
// Nomad's device plugin and nvidia-smi rounding the same card differently never rules it out.
const gpuMemorySlackMiB = 64

// gpuJobName is name's variant for jobs that need a card with at least minMiB of memory, or name
// itself for 0. Nomad fixes a parameterized job's device constraints at registration, so the
// memory a job asks for picks which job it is dispatched to, as Xcode does (jobNameFor).
func gpuJobName(name string, minMiB int) string {
	if minMiB <= 0 {
		return name
	}
	return fmt.Sprintf("%s-gpu%d", name, minMiB)
}

// gpuMinMiB is the least card memory Nomad must hold req's job to: 0 unless req asks for GPU memory
// in a cuda pool, whose nodes may have cards of different sizes. It is the smallest card in the pool
// that fits (less gpuMemorySlackMiB, never less than what req asks), not the request itself, so the
// fleet's cards bound how many variants there are.
func (s *service) gpuMinMiB(ctx context.Context, req JobRequest) (int, error) {
	if req.GPU == nil || req.GPU.MinMemoryGiB <= 0 || s.pools[req.Pool].GPU != compute.BackendCUDA {
		return 0, nil
	}
	need := req.GPU.MinMiB()
	if s.opts.Compute == nil {
		return need, nil
	}
	offers, err := s.opts.Compute(ctx)
	if err != nil {
		return 0, fmt.Errorf("dispatch: list the fleet's GPUs: %w", err)
	}
	var inPool []compute.Offer
	for _, o := range offers {
		if o.Pool == req.Pool {
			inPool = append(inPool, o)
		}
	}
	fit := compute.Rank(inPool, *req.GPU)
	if len(fit) == 0 {
		return 0, fmt.Errorf("dispatch: no GPU can run this job: %s", compute.WhyNone(inPool, *req.GPU))
	}
	card := fit[0].UsableMemoryMiB
	for _, o := range fit[1:] {
		card = min(card, o.UsableMemoryMiB)
	}
	return max(need, card-gpuMemorySlackMiB), nil
}

// registerGPUVariant registers the job gpuJobName names before req is dispatched to it. Registering
// an unchanged job again is a no-op for Nomad, so it needs no memory of which exist.
func (s *service) registerGPUVariant(ctx context.Context, req JobRequest, minMiB int) error {
	pool := s.pools[req.Pool]
	image, err := RunnerImageOrDefault(pool.RunnerImage)
	if err != nil {
		return fmt.Errorf("dispatch: pool %s runner image: %w", pool.Name, err)
	}
	pool.RunnerImage = image
	if err := registerJob(ctx, s.nomad, req.Kind, pool, false, minMiB, ""); err != nil {
		return fmt.Errorf("dispatch: %w", err)
	}
	return nil
}

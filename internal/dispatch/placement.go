package dispatch

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/gm2211/grove/internal/compute"
)

// placePool picks the pool for a job that names none, from what the job asks for. A caller
// describes its job (kind, script, repository, toolchain, image, size); where it runs is the
// control plane's business.
//
// Only shared pools are chosen: a sealed pool is a decision about how much the job is trusted,
// which a job's description doesn't carry, so it stays something the caller asks for by name.
// Among the shared pools that can run the job, macOS ones come first: a macOS guest runs what a
// Linux one does once the job names its toolchain, and it is the only one that runs Apple work,
// which no field of the request tells apart. Linux pools follow, and are the only ones that can
// run a job whose environment is an image with no toolchain. Ties break by name, so the same
// fleet always gives the same answer.
//
// A job asking for a GPU goes only to a GPU pool (placeGPU); a job that doesn't never goes to one,
// so a burst of CI can't sit on the machine's GPU.
func (s *service) placePool(ctx context.Context, req JobRequest) (string, error) {
	if req.GPU != nil {
		return s.placeGPU(ctx, req)
	}
	names := make([]string, 0, len(s.pools))
	for name := range s.pools {
		names = append(names, name)
	}
	sort.Slice(names, func(i, j int) bool {
		di, dj := s.pools[names[i]].OS == "darwin", s.pools[names[j]].OS == "darwin"
		if di != dj {
			return di
		}
		return names[i] < names[j]
	})
	var refused []string
	for _, name := range names {
		pc := s.imagePool(name)
		if pc.Isolated || pc.GPU != "" || pc.Untrusted {
			// A cloud node pool runs a job only when the job names it.
			continue
		}
		if why := pc.refuses(req); why != "" {
			refused = append(refused, name+": "+why)
			continue
		}
		return name, nil
	}
	if len(refused) == 0 {
		return "", fmt.Errorf("dispatch: no shared pool is configured to place this job in")
	}
	return "", fmt.Errorf("dispatch: no pool can run this job (%s)", strings.Join(refused, "; "))
}

// refuses is why pc, a shared pool, can't run req, or "" when it can. It is the cheap half of what
// Submit checks once the pool is known (validateResources, taskImage): enough to choose a pool
// that Submit then accepts.
func (pc PoolConfig) refuses(req JobRequest) string {
	if req.Resources != nil && !pc.fits(*req.Resources) {
		return "its jobs are smaller than the job asks for"
	}
	if req.Xcode && (pc.OS != "darwin" || !pc.Xcode) {
		return "it has no Xcode to share with a job"
	}
	env := req.Environment
	if env == nil {
		return ""
	}
	if pc.OS == "darwin" {
		if env.Toolchain != nil && pc.acceptsToolchain() {
			return ""
		}
		if env.Toolchain == nil {
			return "macOS runs no container image, and the job names no toolchain"
		}
		return "toolchains are not enabled"
	}
	if env.Image == "" {
		// A toolchain alone: only a macOS pool installs one natively.
		return "the job names a toolchain and no image"
	}
	repo := env.Image
	if r, _, ok := strings.Cut(env.Image, "@"); ok {
		repo = r
	} else if r, ok := ParseTagRef(env.Image); ok {
		repo = r
	}
	if !repositoryAllowed(repo, pc.AllowedImages) {
		return "environments.allow does not permit the job's image"
	}
	return ""
}

// placeGPU picks the pool of the best-ranked GPU offer (compute.Rank: an available worker first,
// then fast or big as the job prefers) among the GPU pools that would accept the job. With no
// offer that fits it refuses, saying what the largest GPU of that kind is. Without a catalog
// (Options.Compute nil) it takes the first GPU pool of the job's backend by name.
func (s *service) placeGPU(ctx context.Context, req JobRequest) (string, error) {
	eligible := map[string]bool{}
	var names []string
	for name := range s.pools {
		pc := s.imagePool(name)
		if pc.Isolated || pc.GPU == "" || !req.GPU.WantsBackend(pc.GPU) || pc.refuses(req) != "" {
			continue
		}
		eligible[name] = true
		names = append(names, name)
	}
	sort.Strings(names)
	if len(names) == 0 {
		return "", fmt.Errorf("dispatch: no GPU pool can run this job: fleet.yaml has no shared pool with a %s gpu that accepts it (see docs/GPU.md)", backendWord(req.GPU.Backend))
	}
	if s.opts.Compute == nil {
		return names[0], nil
	}
	offers, err := s.opts.Compute(ctx)
	if err != nil {
		return "", fmt.Errorf("dispatch: list the fleet's GPUs: %w", err)
	}
	var usable []compute.Offer
	for _, o := range offers {
		if eligible[o.Pool] {
			usable = append(usable, o)
		}
	}
	ranked := compute.Rank(usable, *req.GPU)
	if len(ranked) == 0 {
		return "", fmt.Errorf("dispatch: no GPU can run this job: %s", compute.WhyNone(usable, *req.GPU))
	}
	return ranked[0].Pool, nil
}

func backendWord(b compute.Backend) string {
	if b == "" || b == compute.BackendAny {
		return "any"
	}
	return string(b)
}

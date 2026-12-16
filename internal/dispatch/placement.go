package dispatch

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/gm2211/grove/internal/compute"
)

// placePool selects only compatible isolated, non-GPU pools.
func (s *service) placePool(ctx context.Context, req JobRequest) (string, error) {
	if req.GPU != nil {
		return "", fmt.Errorf("dispatch: automatic placement requires a compatible isolated non-GPU pool")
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
		pc := s.pools[name]
		if !pc.Isolated || pc.GPU != "" || pc.Untrusted {
			continue
		}
		if why := pc.refuses(req); why != "" {
			refused = append(refused, name+": "+why)
			continue
		}
		return name, nil
	}
	if len(refused) == 0 {
		return "", fmt.Errorf("dispatch: no compatible isolated pool is configured")
	}
	return "", fmt.Errorf("dispatch: no pool can run this job (%s)", strings.Join(refused, "; "))
}

// refuses is why pc cannot run req, or "" when it can. It is the cheap half of what
// Submit checks once the pool is known (validateResources, taskImage): enough to choose a pool
// that Submit then accepts.
func (pc PoolConfig) refuses(req JobRequest) string {
	if pc.Isolated && len(req.Credentials) > 0 {
		return "sealed jobs cannot reach the credential broker"
	}
	if pc.Isolated && req.Environment != nil {
		return "sealed pools do not support job environments"
	}
	if pc.Isolated && req.Xcode {
		return "sealed pools have no Xcode to share"
	}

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
	for name, pc := range s.pools {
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

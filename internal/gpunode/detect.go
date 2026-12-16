// Package gpunode is the machine side of a GPU node: a Linux machine (in practice a WSL2 distro on
// a Windows desktop) with an NVIDIA card that runs its own Nomad client in a cuda node pool, with
// no Orchard and no VM. It detects the GPU (nvidia-smi), reports it on the node's broker poll,
// collects the node's Nomad identity from that same poll (spec S5: no new route) and keeps the
// Nomad client's TLS files and config in step with it. See docs/GPU.md "Windows and Linux GPU
// nodes".
package gpunode

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/gm2211/grove/internal/compute"
)

// NvidiaSMIArgs is the nvidia-smi query Detect runs: one CSV line per GPU.
var NvidiaSMIArgs = []string{"--query-gpu=name,memory.total,compute_cap", "--format=csv,noheader,nounits"}

// NvidiaSMIPaths are where nvidia-smi is looked for, in order: WSL2's copy of the Windows driver's
// tools first, then the usual Linux places.
var NvidiaSMIPaths = []string{"/usr/lib/wsl/lib/nvidia-smi", "/usr/bin/nvidia-smi", "/usr/local/bin/nvidia-smi"}

// Runner runs a host command (install.Runner's shape).
type Runner interface {
	Run(ctx context.Context, name string, args ...string) (stdout, stderr string, err error)
}

// Detect asks nvidia-smi (the first of NvidiaSMIPaths that exists, per exists) what GPUs this
// machine has.
func Detect(ctx context.Context, r Runner, exists func(string) bool) ([]compute.GPU, error) {
	for _, p := range NvidiaSMIPaths {
		if exists != nil && !exists(p) {
			continue
		}
		out, stderr, err := r.Run(ctx, p, NvidiaSMIArgs...)
		if err != nil {
			return nil, fmt.Errorf("nvidia-smi: %v %s", err, strings.TrimSpace(stderr))
		}
		return ParseNvidiaSMI(out)
	}
	return nil, errors.New("no nvidia-smi: the NVIDIA driver is not installed (on Windows, install the GeForce/Studio driver; WSL2 then sees the card)")
}

// ParseNvidiaSMI reads NvidiaSMIArgs' output: one GPU per kind of card, most memory first, with how
// many of that kind there are. Cards of different kinds stay apart, so each is offered with its own
// memory.
func ParseNvidiaSMI(out string) ([]compute.GPU, error) {
	var gpus []compute.GPU
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		f := strings.Split(line, ",")
		if len(f) < 2 {
			return nil, fmt.Errorf("nvidia-smi: unexpected line %q", line)
		}
		mem, err := strconv.Atoi(strings.TrimSpace(f[1]))
		if err != nil || mem <= 0 {
			return nil, fmt.Errorf("nvidia-smi: unreadable memory in %q", line)
		}
		g := compute.GPU{Backend: compute.BackendCUDA, Vendor: "nvidia", Model: compute.Slug(strings.TrimSpace(f[0])), MemoryMiB: mem, Count: 1}
		if len(f) > 2 {
			g.ComputeCapability = strings.TrimSpace(f[2])
		}
		same := slices.IndexFunc(gpus, func(o compute.GPU) bool {
			return o.Model == g.Model && o.MemoryMiB == g.MemoryMiB && o.ComputeCapability == g.ComputeCapability
		})
		if same >= 0 {
			gpus[same].Count++
			continue
		}
		gpus = append(gpus, g)
	}
	if len(gpus) == 0 {
		return nil, errors.New("nvidia-smi lists no GPU")
	}
	slices.SortStableFunc(gpus, func(a, b compute.GPU) int { return b.MemoryMiB - a.MemoryMiB })
	return gpus, nil
}

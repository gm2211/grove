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
func Detect(ctx context.Context, r Runner, exists func(string) bool) (compute.GPU, error) {
	for _, p := range NvidiaSMIPaths {
		if exists != nil && !exists(p) {
			continue
		}
		out, stderr, err := r.Run(ctx, p, NvidiaSMIArgs...)
		if err != nil {
			return compute.GPU{}, fmt.Errorf("nvidia-smi: %v %s", err, strings.TrimSpace(stderr))
		}
		return ParseNvidiaSMI(out)
	}
	return compute.GPU{}, errors.New("no nvidia-smi: the NVIDIA driver is not installed (on Windows, install the GeForce/Studio driver; WSL2 then sees the card)")
}

// ParseNvidiaSMI reads NvidiaSMIArgs' output. Several GPUs count as one offer of the smallest
// one's memory: a job asks for one GPU, and must fit whichever it gets.
func ParseNvidiaSMI(out string) (compute.GPU, error) {
	var g compute.GPU
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		f := strings.Split(line, ",")
		if len(f) < 2 {
			return compute.GPU{}, fmt.Errorf("nvidia-smi: unexpected line %q", line)
		}
		mem, err := strconv.Atoi(strings.TrimSpace(f[1]))
		if err != nil || mem <= 0 {
			return compute.GPU{}, fmt.Errorf("nvidia-smi: unreadable memory in %q", line)
		}
		capability := ""
		if len(f) > 2 {
			capability = strings.TrimSpace(f[2])
		}
		if g.Count == 0 || mem < g.MemoryMiB {
			g.Model, g.MemoryMiB, g.ComputeCapability = compute.Slug(strings.TrimSpace(f[0])), mem, capability
		}
		g.Count++
	}
	if g.Count == 0 {
		return compute.GPU{}, errors.New("nvidia-smi lists no GPU")
	}
	g.Backend, g.Vendor = compute.BackendCUDA, "nvidia"
	return g, nil
}

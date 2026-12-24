package dispatch

import (
	"bytes"
	"context"
	"fmt"
	"github.com/gm2211/grove/internal/compute"
	"os"
	"path/filepath"
	"strings"
	"text/template"

	"github.com/gm2211/grove/internal/nomad"
	nomadjobs "github.com/gm2211/grove/nomad/jobs"
)

// PoolConfig is what EnsureJobs needs to know about one fleet.yaml pool to render its
// parameterized Nomad jobs.
type PoolConfig struct {
	Name        string
	RunnerImage string
	// CPU/Memory are this pool's per-JOB Nomad resource defaults (MHz / MiB) — see
	// fleet.Pool.JobCPU/JobMemory. These size every build/agent/shell job's `resources` block for
	// this pool; they are distinct from the pool's VM-level cpu/memory (fleet.Pool.CPU/Memory, the
	// Orchard VM's own sizing). Zero means "let the job template fall back to its own hardcoded
	// default (2000 MHz / 4096 MiB)" — callers that know the pool (internal/cli/serve.go) instead
	// pass fleet.Pool.JobCPUOrDefault()/JobMemoryOrDefault() so that fallback is rarely hit.
	CPU    int
	Memory int
	// Isolated marks a sealed pool (fleet.yaml `network: isolated`): its VMs can't reach home, so
	// every kind is registered from nomad/jobs/sandbox.nomad.hcl instead, which runs on the
	// control plane and drives the job in a sealed VM from outside (see internal/sandbox).
	Isolated bool
	// Offline marks a sealed pool whose VMs reach no address at all (fleet.yaml `network:
	// offline`), the only kind a private job (JobRequest.Private) runs in.
	Offline bool
	// PrivateModels is fleet.yaml `privateModels.models` for an offline macOS pool: the models a
	// private job may name.
	PrivateModels []string
	// PrivateServer is fleet.yaml `privateModels.server`: the model server program, inside the
	// model share. Submit passes it to the runner as the private_server meta.
	PrivateServer string
	// Slots is how many jobs one of a sealed pool's VMs runs at once (see sandbox.Slots), since
	// no Nomad client in the VM counts them. Values below 1 mean 1.
	Slots int
	// OS is a sealed pool's guest OS ("linux" or "darwin", see sandbox.Request.OS), which picks
	// how `grove sandbox run` drives its jobs. "" means linux.
	OS string
	// NodePool, when set, pins this pool's jobs to the Nomad node pool of that name, which
	// EnsureJobs creates if needed. Set it for a shared pool whose VMs enrol into their own node
	// pool (Nomad over mutual TLS, see fleet.Reconciler.Enrol). Sealed pools ignore it: their jobs
	// run on the control plane's own client.
	NodePool string
	// Fallback is the pool this pool's jobs move to when none of its nodes can place them (see
	// fleet.Spec.FallbackFor), or "" to keep them waiting here.
	Fallback string
	// AllowedImages is fleet.yaml `environments.allow` for this pool: exact repositories or
	// prefixes ending in "/" a job's Environment.Image may come from (see
	// ValidateEnvironmentImage). Empty means the pool accepts no environment.
	AllowedImages []string
	// Toolchains is fleet.yaml `toolchains.enabled` for a shared macOS pool: its workers install
	// and run the native Toolchain of a job's Environment, so such a job may be submitted to it or
	// fall back to it. Never set on a Linux or sealed pool.
	Toolchains bool
	// Xcode is fleet.yaml `hostXcode` on the shared macOS pool: its VMs may carry the Mac's Xcode,
	// so EnsureJobs also registers an Xcode variant of every kind (see jobNameFor) for jobs with
	// JobRequest.Xcode. Never set on a Linux or sealed pool.
	Xcode bool
	// GPU is fleet.yaml `gpu.backend` for a GPU pool, "" for any other: only jobs that ask for a
	// GPU of this backend are placed in it automatically, and a GPU job is accepted only by a pool
	// of its backend.
	GPU compute.Backend
	// NoBroker marks a GPU node pool (fleet.Pool.Nodes): its nodes run no credential broker, so
	// Submit refuses JobRequest.Credentials there and gives no private-repo clone token.
	NoBroker bool
	// Untrusted marks a cloud node pool (fleet.Pool.CloudNodes): machines grove trusts with
	// nothing. Placement never picks it (a job must name it), no job falls back into it, and
	// Submit refuses named secrets and credentials there (NoBroker is set too) and gives no clone
	// token. The job record says the job ran there (Job.Untrusted).
	Untrusted bool
}

// templateData is what a nomad/jobs/<kind>.nomad.hcl template is rendered with — see
// nomad/jobs/README.md's "Rendering" section (the images/jobs agent's authoritative contract for
// these templates). CPU/Memory come from the pool's PoolConfig; a pool built without them (CPU==0
// && Memory==0) leaves every job at the templates' own hardcoded defaults (2000 MHz / 4096 MiB).
type templateData struct {
	Kind        Kind
	Pool        string
	CPU         int
	Memory      int
	RunnerImage string
	// GroveBin and Slots are only used by sandbox.nomad.hcl: the grove binary the control plane's
	// Nomad client runs, and the pool's per-VM slot count.
	GroveBin string
	Slots    int
	// OS is the pool's guest OS for sandbox.nomad.hcl's --os; "" for a Linux pool.
	OS string
	// NodePool is the Nomad node pool the job is pinned to, "" for none.
	NodePool string
	// Xcode makes the job the Xcode variant: it is named grove-<kind>-<pool>-xcode and adds a
	// constraint on the client node meta xcode = "true".
	Xcode bool
	// GPU is the pool's GPU backend: "cuda" asks Nomad for one NVIDIA GPU (device "nvidia/gpu")
	// for the job's main task, which the docker driver then hands the container.
	GPU string
	// Machines marks a pool of GPU or cloud nodes (fleet.Pool.Machines). Such a node runs its own
	// Nomad client with no meta.pool (only a fleet VM's startup script writes that), so the job is
	// held to the pool by NodePool alone, which the node's introduction token binds it to.
	Machines bool
	// GPUMinMiB, when set, makes the job the variant for that much GPU memory: it is named
	// grove-<kind>-<pool>-gpu<MiB> and Nomad gives it only a card with at least so much.
	GPUMinMiB int
}

// MacOS reports whether the pool's guest is macOS (raw_exec as the job user, no containers): its OS
// says darwin, or it is the pool named macos. The templates branch on this, never on the name, so
// a second macOS pool (fleet.yaml os: macos, e.g. the metal GPU pool) gets macOS jobs.
func (d templateData) MacOS() bool { return d.OS == "darwin" || d.Pool == "macos" }

// DefaultRunnerImage is the container a Linux job runs in when its pool names no runnerImage, and
// so the image a build's `source` task holds the private-repo clone token in. It is pinned by
// digest: a tag (it used to be :latest) is whatever the last push to the repository made it, while
// a job's environment image must already be a digest. This is the multi-arch index images.yml
// pushed as sha-1e43cb9.
//
// A newer images/runner does not become the default by being pushed: scripts/pin-runner-image.sh
// writes its digest here, for a commit (docs/IMAGES.md "The default runner image").
const DefaultRunnerImage = "ghcr.io/gm2211/grove-runner@sha256:206f7ef0cada2c22a1cd916dc065fde1154b3ac12e89e7f2cf19c0cfc86d5be6"

// RunnerImageOrDefault validates the reference before it enters HCL and embedded shell text.
func RunnerImageOrDefault(value string) (string, error) {
	if value == "" {
		return DefaultRunnerImage, nil
	}
	if len(value) > 512 {
		return "", fmt.Errorf("runner image reference exceeds 512 bytes")
	}
	for _, r := range value {
		if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || strings.ContainsRune("._-/:@+", r)) {
			return "", fmt.Errorf("runner image reference contains unsafe character %q", r)
		}
	}
	if strings.ContainsRune("-.:@/", rune(value[0])) {
		return "", fmt.Errorf("runner image reference has invalid prefix")
	}
	return value, nil
}

// allKinds lists every job kind grove registers a parameterized Nomad job for.
var allKinds = []Kind{KindBuild, KindAgent, KindShell}

// EnsureJobs registers the parameterized Nomad job grove-<kind>-<pool> for every kind × pool,
// rendering nomad/jobs/<kind>.nomad.hcl (a text/template, see that package) once per pool.
func EnsureJobs(ctx context.Context, nc nomad.Client, pools []PoolConfig) error {
	normalizedPools := make([]PoolConfig, len(pools))
	copy(normalizedPools, pools)
	for i := range normalizedPools {
		runnerImage, err := RunnerImageOrDefault(normalizedPools[i].RunnerImage)
		if err != nil {
			return fmt.Errorf("nomadjobs: pool %s runner image: %w", normalizedPools[i].Name, err)
		}
		normalizedPools[i].RunnerImage = runnerImage
	}

	groveBin := ""
	for _, pool := range normalizedPools {
		if pool.Isolated {
			bin, err := groveBinary()
			if err != nil {
				return fmt.Errorf("nomadjobs: pool %s is sealed, and its jobs run grove itself: %w", pool.Name, err)
			}
			groveBin = bin
			break
		}
	}

	for _, pool := range normalizedPools {
		if pool.NodePool == "" || pool.Isolated {
			continue
		}
		pools, ok := nomad.AsNodePools(nc)
		if !ok {
			return fmt.Errorf("nomadjobs: pool %s needs node pool %s, and this Nomad client can't create one", pool.Name, pool.NodePool)
		}
		if err := pools.EnsureNodePool(ctx, pool.NodePool, "grove fleet pool "+pool.Name); err != nil {
			return fmt.Errorf("nomadjobs: %w", err)
		}
	}

	for _, kind := range allKinds {
		for _, pool := range normalizedPools {
			variants := []bool{false}
			if pool.Xcode && !pool.Isolated && pool.OS == "darwin" {
				variants = append(variants, true)
			}
			for _, xcode := range variants {
				if err := registerJob(ctx, nc, kind, pool, xcode, 0, groveBin); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// registerJob renders kind's template for pool and registers it. pool.RunnerImage is already
// resolved (RunnerImageOrDefault).
func registerJob(ctx context.Context, nc nomad.Client, kind Kind, pool PoolConfig, xcode bool, gpuMinMiB int, groveBin string) error {
	file := fmt.Sprintf("%s.nomad.hcl", kind)
	if pool.Isolated {
		file = sandboxJobFile
	}
	tmpl, err := template.New(file).ParseFS(nomadjobs.FS, file)
	if err != nil {
		return fmt.Errorf("nomadjobs: parse template %s: %w", file, err)
	}
	var buf bytes.Buffer
	data := templateData{Kind: kind, Pool: pool.Name, CPU: pool.CPU, Memory: pool.Memory, RunnerImage: pool.RunnerImage, GroveBin: groveBin, Slots: max(pool.Slots, 1), OS: pool.OS, Xcode: xcode, GPU: string(pool.GPU), Machines: pool.NoBroker || pool.Untrusted, GPUMinMiB: gpuMinMiB}
	if !pool.Isolated {
		data.NodePool = pool.NodePool
	}
	if err := tmpl.ExecuteTemplate(&buf, file, data); err != nil {
		return fmt.Errorf("nomadjobs: render %s/%s: %w", kind, pool.Name, err)
	}
	if err := nc.RegisterJobFile(ctx, buf.String()); err != nil {
		return fmt.Errorf("nomadjobs: register %s: %w", gpuJobName(jobNameFor(JobRequest{Kind: kind, Xcode: xcode}, pool.Name), gpuMinMiB), err)
	}
	return nil
}

// sandboxJobFile is the template every kind of a sealed pool is registered from.
const sandboxJobFile = "sandbox.nomad.hcl"

// groveBinary is the grove binary sealed pools' jobs run on the control plane. It is this very
// binary, since EnsureJobs runs inside `grove serve` there. Overridden in tests.
var groveBinary = func() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	return stableGroveBinary(exe)
}

// stableGroveBinary prefers Homebrew's version-independent link (…/bin/grove) over the versioned
// Cellar path os.Executable reports, which `brew upgrade` removes from under the registered jobs.
// It also refuses a path the job file can't carry safely.
func stableGroveBinary(exe string) (string, error) {
	if prefix, _, ok := strings.Cut(exe, "/Cellar/grove/"); ok {
		link := filepath.Join(prefix, "bin", "grove")
		if _, err := os.Stat(link); err == nil {
			exe = link
		}
	}
	if !filepath.IsAbs(exe) || strings.ContainsAny(exe, "\"\\\n$%") {
		return "", fmt.Errorf("unusable grove binary path %q", exe)
	}
	return exe, nil
}

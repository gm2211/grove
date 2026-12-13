// Package compute is grove's model of a machine's accelerator: what a worker has (GPU), what a job
// asks for (Request), and where a job can go (Offer, Rank). It is pure: the fleet package builds
// offers from Orchard's worker labels, dispatch ranks them, and the API, CLI and MCP show them.
package compute

import (
	"fmt"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// Backend is the GPU programming model a job is written for.
type Backend string

const (
	// BackendCUDA is an NVIDIA GPU driven through CUDA (PyTorch, JAX, vLLM, llama.cpp's CUDA build).
	BackendCUDA Backend = "cuda"
	// BackendMetal is an Apple GPU driven through Metal (MLX, PyTorch MPS, llama.cpp's Metal build).
	BackendMetal Backend = "metal"
	// BackendAny lets the control plane choose (Request.Backend "" means the same).
	BackendAny Backend = "any"
)

// Valid reports whether b names a backend a worker can have (not BackendAny).
func (b Backend) Valid() bool { return b == BackendCUDA || b == BackendMetal }

// Vendor is the GPU maker each backend implies.
func (b Backend) Vendor() string {
	switch b {
	case BackendCUDA:
		return "nvidia"
	case BackendMetal:
		return "apple"
	}
	return ""
}

// GPU is one machine's accelerator as its worker advertises it.
type GPU struct {
	Backend Backend `json:"backend"`
	Vendor  string  `json:"vendor"`
	// Model is a slug of the marketing name: "apple-m5-max", "nvidia-geforce-rtx-5080".
	Model string `json:"model,omitempty"`
	// MemoryMiB is the GPU's own memory (VRAM) on a discrete card, or the machine's whole unified
	// memory on Apple silicon, where CPU and GPU share it (Unified).
	MemoryMiB int  `json:"memoryMiB"`
	Unified   bool `json:"unified"`
	// Cores is the GPU core count where the machine reports one (Apple silicon).
	Cores int `json:"cores,omitempty"`
	// ComputeCapability is CUDA's "major.minor" (12.0 for Blackwell consumer cards).
	ComputeCapability string `json:"computeCapability,omitempty"`
	// Count is how many such GPUs the machine has (at least 1).
	Count int `json:"count"`
}

// Orchard worker labels a worker Mac advertises its GPU with. The worker wrapper sets them at every
// start (internal/install workerWrapper), beside the xcode label.
const (
	LabelBackend  = "gpu"            // "metal" (or "cuda")
	LabelModel    = "gpu-model"      // slug, [a-z0-9-]
	LabelMemory   = "gpu-memory-mib" // decimal MiB
	LabelCores    = "gpu-cores"      // decimal
	LabelCompute  = "gpu-compute"    // CUDA compute capability, "12.0"
	LabelGPUCount = "gpu-count"      // decimal, default 1
)

var (
	modelRE   = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)
	computeRE = regexp.MustCompile(`^[0-9]{1,2}\.[0-9]{1,2}$`)
)

// FromLabels reads a worker's GPU from its labels, and ok=false when it advertises none or the
// labels don't parse (a malformed label is ignored, never guessed at).
func FromLabels(labels map[string]string) (GPU, bool) {
	b := Backend(labels[LabelBackend])
	if !b.Valid() {
		return GPU{}, false
	}
	mem, err := strconv.Atoi(labels[LabelMemory])
	if err != nil || mem <= 0 {
		return GPU{}, false
	}
	g := GPU{Backend: b, Vendor: b.Vendor(), MemoryMiB: mem, Unified: b == BackendMetal, Count: 1}
	if m := labels[LabelModel]; modelRE.MatchString(m) {
		g.Model = m
	}
	if c, err := strconv.Atoi(labels[LabelCores]); err == nil && c > 0 {
		g.Cores = c
	}
	if cc := labels[LabelCompute]; computeRE.MatchString(cc) {
		g.ComputeCapability = cc
	}
	if n, err := strconv.Atoi(labels[LabelGPUCount]); err == nil && n > 0 {
		g.Count = n
	}
	return g, true
}

// Slug turns a GPU's marketing name into a Model: lowercase, runs of anything else become "-".
func Slug(name string) string {
	var b strings.Builder
	dash := false
	for _, r := range strings.ToLower(name) {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' {
			b.WriteRune(r)
			dash = false
			continue
		}
		if !dash && b.Len() > 0 {
			b.WriteByte('-')
			dash = true
		}
	}
	s := strings.TrimSuffix(b.String(), "-")
	if len(s) > 64 {
		s = strings.TrimSuffix(s[:64], "-")
	}
	return s
}

// Prefer says what to optimise when more than one machine fits.
type Prefer string

const (
	// PreferFast picks a dedicated (CUDA) GPU before a unified-memory one, then the most memory.
	PreferFast Prefer = "fast"
	// PreferBig picks the most usable GPU memory.
	PreferBig Prefer = "big"
)

// Request is what a job asks of the GPU it runs on (JobRequest.GPU).
type Request struct {
	// Backend is "cuda", "metal", or "any"/"" for whichever fits.
	Backend Backend `json:"backend,omitempty"`
	// MinMemoryGiB is the least GPU memory the job needs, in GiB (VRAM, or the part of unified
	// memory the job's VM can give the GPU). 0 means any.
	MinMemoryGiB float64 `json:"minMemoryGiB,omitempty"`
	// Prefer is "fast" (the default) or "big".
	Prefer Prefer `json:"prefer,omitempty"`
}

// MaxMemoryGiB bounds Request.MinMemoryGiB: no machine grove runs on has more.
const MaxMemoryGiB = 4096

// Validate refuses a request no machine could meet because it doesn't parse.
func (r Request) Validate() error {
	switch r.Backend {
	case "", BackendAny, BackendCUDA, BackendMetal:
	default:
		return fmt.Errorf("gpu.backend must be %q, %q or %q, got %q", BackendCUDA, BackendMetal, BackendAny, r.Backend)
	}
	if math.IsNaN(r.MinMemoryGiB) || r.MinMemoryGiB < 0 || r.MinMemoryGiB > MaxMemoryGiB {
		return fmt.Errorf("gpu.minMemoryGiB must be between 0 and %d", MaxMemoryGiB)
	}
	switch r.Prefer {
	case "", PreferFast, PreferBig:
	default:
		return fmt.Errorf("gpu.prefer must be %q or %q, got %q", PreferFast, PreferBig, r.Prefer)
	}
	return nil
}

// WantsBackend reports whether a GPU of backend b is what r asks for.
func (r Request) WantsBackend(b Backend) bool {
	return r.Backend == "" || r.Backend == BackendAny || r.Backend == b
}

// minMiB is r.MinMemoryGiB in MiB, rounded up.
func (r Request) minMiB() int { return int(math.Ceil(r.MinMemoryGiB * 1024)) }

// Offer is one place a GPU job can run: a pool's VM (or node) on one worker with a GPU.
type Offer struct {
	Worker string `json:"worker"`
	Pool   string `json:"pool"`
	GPU    GPU    `json:"gpu"`
	// UsableMemoryMiB is what a job there can actually give the GPU: the card's VRAM, or on
	// Apple silicon the GPU's share of the pool VM's memory (UnifiedUsable), never more than the
	// machine has.
	UsableMemoryMiB int  `json:"usableMemoryMiB"`
	Online          bool `json:"online"`
	Paused          bool `json:"paused"`
}

// Available reports whether the offer's worker can take a job now.
func (o Offer) Available() bool { return o.Online && !o.Paused }

// UnifiedUsable is how much of a VM's memory (MiB) Metal lets the GPU wire: macOS's default
// working-set limit is about three quarters of RAM, which is also what a model can count on.
func UnifiedUsable(vmMemoryMiB, hostMemoryMiB int) int {
	m := vmMemoryMiB
	if hostMemoryMiB > 0 && (m == 0 || m > hostMemoryMiB) {
		m = hostMemoryMiB
	}
	return m * 3 / 4
}

// Fits reports whether o can run a job asking r, and if not, why.
func (o Offer) Fits(r Request) (bool, string) {
	if !r.WantsBackend(o.GPU.Backend) {
		return false, fmt.Sprintf("it has %s, the job asks for %s", o.GPU.Backend, r.Backend)
	}
	if o.UsableMemoryMiB < r.minMiB() {
		return false, fmt.Sprintf("its GPU can use %s, the job needs %s", GiB(o.UsableMemoryMiB), GiB(r.minMiB()))
	}
	return true, ""
}

// GiB formats MiB as "16 GiB" / "71.5 GiB".
func GiB(mib int) string {
	g := float64(mib) / 1024
	if g == math.Trunc(g) {
		return fmt.Sprintf("%.0f GiB", g)
	}
	return fmt.Sprintf("%.1f GiB", g)
}

// Rank returns the offers that fit r, best first: available ones before the rest (a job for an
// offline Mac waits for it), then by r.Prefer, then by worker and pool name so the same fleet always
// gives the same answer. fast puts a dedicated GPU before a unified one, then more memory; big puts
// more usable memory first.
func Rank(offers []Offer, r Request) []Offer {
	var out []Offer
	for _, o := range offers {
		if ok, _ := o.Fits(r); ok {
			out = append(out, o)
		}
	}
	big := r.Prefer == PreferBig
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.Available() != b.Available() {
			return a.Available()
		}
		if !big && a.GPU.Unified != b.GPU.Unified {
			return !a.GPU.Unified
		}
		if a.UsableMemoryMiB != b.UsableMemoryMiB {
			return a.UsableMemoryMiB > b.UsableMemoryMiB
		}
		if a.Worker != b.Worker {
			return a.Worker < b.Worker
		}
		return a.Pool < b.Pool
	})
	return out
}

// WhyNone explains why no offer fits r, naming the closest there is, for a 400 a caller can act on.
func WhyNone(offers []Offer, r Request) string {
	var match []Offer
	for _, o := range offers {
		if r.WantsBackend(o.GPU.Backend) {
			match = append(match, o)
		}
	}
	want := "GPU"
	if r.Backend != "" && r.Backend != BackendAny {
		want = string(r.Backend) + " GPU"
	}
	if len(match) == 0 {
		if len(offers) == 0 {
			return "no worker in the fleet advertises a GPU that a GPU pool can use (see `grove compute`)"
		}
		return fmt.Sprintf("no worker in a GPU pool has a %s (see `grove compute`)", want)
	}
	best := match[0]
	for _, o := range match[1:] {
		if o.UsableMemoryMiB > best.UsableMemoryMiB {
			best = o
		}
	}
	return fmt.Sprintf("the job needs %s of GPU memory and the largest %s is %s (%s in pool %s)",
		GiB(r.minMiB()), want, GiB(best.UsableMemoryMiB), best.Worker, best.Pool)
}

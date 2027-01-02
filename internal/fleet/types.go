// Package fleet holds the desired-state model (fleet.yaml) and the reconciler that makes Orchard
// match it.
package fleet

import (
	"strconv"

	"github.com/gm2211/grove/internal/compute"
	"strings"
	"time"
)

// Pool describes one class of worker VM to keep running on matching Orchard workers.
type Pool struct {
	Name  string `yaml:"name" json:"name"`
	Image string `yaml:"image" json:"image"`
	// PerWorker is how many VMs of this pool each matching worker should run.
	PerWorker int      `yaml:"perWorker" json:"perWorker"`
	CPU       uint64   `yaml:"cpu" json:"cpu"`
	Memory    uint64   `yaml:"memory" json:"memory"` // MiB
	DiskSize  uint64   `yaml:"disk,omitempty" json:"disk,omitempty"`
	TTL       Duration `yaml:"ttl,omitempty" json:"ttl,omitempty"`
	// RecycleDiskGiB rebuilds an idle VM of this pool once it holds this many GB of its worker
	// Mac's disk (VMDisks). Unset: DefaultMacOSRecycleDiskGiB for a macOS pool, off for Linux;
	// negative turns it off.
	RecycleDiskGiB int `yaml:"recycleDiskGiB,omitempty" json:"recycleDiskGiB,omitempty"`
	// Labels are sent to Orchard as the created VM's labels, in addition to the
	// org.cirruslabs.orchard.worker-name pin grove always sets (see internal/orchard/client.go
	// vmToV1). Orchard's scheduler treats a VM's labels as a hard selector — it only ever places
	// a VM on a worker whose own labels are a *superset* of the VM's (see
	// internal/controller/scheduler.schedulingLoopIteration in the gm2211/orchard fork) — so
	// every key here must also be present, with the same value, on any worker meant to run this
	// pool (pass it via `orchard worker run --labels k=v`). A label that no worker carries means
	// VMs of this pool sit "pending" forever, since no worker ever satisfies the selector. This
	// is unrelated to grove's own pool/host bookkeeping: a VM's pool and host are derived from
	// its name and observed placement (see ParseVMName), never labelled.
	Labels map[string]string `yaml:"labels,omitempty" json:"labels,omitempty"`
	// WorkerSelector restricts the pool to workers whose labels contain these entries. Unlike
	// Labels above, this is evaluated entirely by grove itself while planning (internal/fleet
	// Reconciler.Plan) and never reaches Orchard.
	WorkerSelector map[string]string `yaml:"workerSelector,omitempty" json:"workerSelector,omitempty"`
	// PreferWorkers was a soft WorkerSelector in an earlier grove. It is ignored now, with a
	// warning (Spec.Warnings): no pool names a Mac; grove runs it on every Mac that is up and can
	// get its image (ImageHolds). Kept only so an old fleet.yaml still loads.
	PreferWorkers map[string]string `yaml:"preferWorkers,omitempty" json:"preferWorkers,omitempty"`
	// Scripts run inside the guest (see ARCHITECTURE.md → Recycling). Paths or inline.
	StartupScript   string   `yaml:"startupScript,omitempty" json:"startupScript,omitempty"`
	ShutdownScript  string   `yaml:"shutdownScript,omitempty" json:"shutdownScript,omitempty"`
	ShutdownTimeout Duration `yaml:"shutdownTimeout,omitempty" json:"shutdownTimeout,omitempty"`
	Username        string   `yaml:"username,omitempty" json:"username,omitempty"`
	Password        string   `yaml:"password,omitempty" json:"password,omitempty"`
	// AllowDockerSocket is no longer supported and only kept so Load can refuse it by name: the
	// socket gave every job root on the guest, past the fence that keeps jobs off home networks.
	AllowDockerSocket bool `yaml:"allowDockerSocket,omitempty" json:"allowDockerSocket,omitempty"`
	// Network chooses what this pool's VMs can reach. Empty or "shared" keeps Tart's default
	// shared NAT, where a guest reaches everything its host Mac reaches (though its jobs never do:
	// see homeFenceScript): the LAN, the host's own
	// services, and the whole tailnet through the host. "isolated" runs each VM on Softnet with
	// the host blocked, so the guest reaches only public addresses, and gives it its own tagged
	// tailnet login for the one control-plane port it needs (see isolation.go and
	// docs/OPERATIONS.md "Isolating a pool's network").
	Network string `yaml:"network,omitempty" json:"network,omitempty"`
	// RunnerImage selects the fixed outer container used by every Linux Nomad job in this pool.
	// It is independent of the VM image above and opt-in per-dispatch nested Docker overrides.
	// Unset, it is dispatch.DefaultRunnerImage, a digest. Set, it should be a digest too
	// ("ghcr.io/acme/runner@sha256:<64 hex>"): a tag is accepted, with a warning (Spec.Warnings).
	RunnerImage string `yaml:"runnerImage,omitempty" json:"runnerImage,omitempty"`
	// Environments lets this pool's build jobs name the image they run in (JobRequest.Environment).
	// Unset, a job gets only RunnerImage. Not for macOS or sealed pools.
	Environments *PoolEnvironments `yaml:"environments,omitempty" json:"environments,omitempty"`
	// Toolchains lets a job's native toolchain (JobRequest.Environment.Toolchain) run on this pool,
	// and lets such a job fall back to it from a Linux pool. Only for the shared macOS pool.
	Toolchains *PoolToolchains `yaml:"toolchains,omitempty" json:"toolchains,omitempty"`
	// HostXcode shares each worker Mac's own Xcode (/Applications/Xcode.app) read-only with that
	// Mac's guests in this pool. It is limited to the macos pool. A Mac advertises its Xcode as the
	// Orchard worker label WorkerLabelXcode; one without Xcode still runs the pool's VMs, just
	// without it. BuildVersion, when set, narrows sharing to Macs whose Xcode is that build.
	HostXcode *HostXcodeConfig `yaml:"hostXcode,omitempty" json:"hostXcode,omitempty"`
	// PrivateModels lets this pool run private jobs (docs/PRIVATE-JOBS.md) on these local models.
	// Only for a `network: offline` macOS pool. Each worker Mac shares PrivateModelsPath read-only
	// with the pool's guests.
	PrivateModels *PrivateModelsConfig `yaml:"privateModels,omitempty" json:"privateModels,omitempty"`
	// JobCPU/JobMemory are this pool's per-JOB Nomad resource defaults (MHz / MiB) — they size the
	// `resources` block of every build/agent/shell job dispatched against this pool (see
	// dispatch.PoolConfig, threaded through by internal/cli/serve.go's poolConfigs). These are
	// deliberately distinct from CPU/Memory above, which size the pool's Orchard VMs themselves
	// (the VM the job then runs inside) — a job's resources request is a slice of that VM's
	// capacity, not the same number. Zero means "use the built-in default" — see
	// JobCPUOrDefault/JobMemoryOrDefault.
	JobCPU    uint64 `yaml:"jobCPU,omitempty" json:"jobCPU,omitempty"`
	JobMemory uint64 `yaml:"jobMemory,omitempty" json:"jobMemory,omitempty"`
	// Fallback names the pool this pool's jobs move to when they can't be placed here (see
	// Spec.FallbackFor): another shared pool with the same guest OS. Empty, or FallbackNone, means
	// none. A pool of the other OS is ignored, with a warning: a Linux job never runs on macOS.
	Fallback string `yaml:"fallback,omitempty" json:"fallback,omitempty"`
	// MinPerWorker and MaxPerWorker make a shared pool elastic: each matching worker runs between
	// min and max of its VMs, more while jobs wait for the pool, fewer once they sit idle, and a
	// full worker swaps an idle VM of another elastic pool for one of this pool (see
	// autoscale.go). Setting MaxPerWorker turns this on; MinPerWorker then defaults to 0 and
	// PerWorker is ignored. Unset, the pool runs exactly PerWorker VMs per worker, as always.
	MinPerWorker *int `yaml:"minPerWorker,omitempty" json:"minPerWorker,omitempty"`
	MaxPerWorker *int `yaml:"maxPerWorker,omitempty" json:"maxPerWorker,omitempty"`
	// OS is the guest OS of the pool's VMs: "macos" or "linux". Unset, the pool named "macos" is
	// macOS and every other pool is Linux, as before; set it to run a second macOS pool, such as
	// the metal GPU pool.
	OS string `yaml:"os,omitempty" json:"os,omitempty"`
	// GPU makes this a GPU pool: its VMs run only on workers that advertise a GPU of this backend
	// (compute.LabelBackend, implied in Selector), only jobs that ask for a GPU are placed in it
	// automatically, and its workers' GPUs are offered in GET /compute. See docs/GPU.md.
	GPU *PoolGPU `yaml:"gpu,omitempty" json:"gpu,omitempty"`
	// Cloud makes this a pool of cloud nodes: rented Linux machines grove trusts with nothing
	// (docs/CLOUD.md). Like a GPU node pool it has no VMs: each node an operator added with
	// `grove cloud add` runs its own Nomad client in this pool's node pool. The control plane dials
	// OUT to each node over SSH and carries the node's Nomad RPC home inside that connection, so the
	// node never connects to the operator's machines and never joins the tailnet. A job runs here
	// only when it names the pool; it gets no named secret, no credential and no clone token.
	Cloud *PoolCloud `yaml:"cloud,omitempty" json:"cloud,omitempty"`
}

// PoolCloud is Pool.Cloud. It has no settings yet; its presence is what marks the pool.
type PoolCloud struct{}

// CloudNodes reports whether p is a pool of cloud nodes (Pool.Cloud).
func (p Pool) CloudNodes() bool { return p.Cloud != nil }

// Machines reports whether p's members are machines with a Nomad client of their own (GPU nodes or
// cloud nodes) rather than Orchard VMs: the reconciler makes no VM for it, and no job falls back
// into it.
func (p Pool) Machines() bool { return p.Nodes() || p.CloudNodes() }

// PoolGPU is Pool.GPU.
type PoolGPU struct {
	// Backend is the GPU the pool's workers must have: "metal" for a macOS pool (the VM uses the
	// Mac's GPU through Virtualization.framework's paravirtualized Metal device), or "cuda" for a
	// pool of GPU nodes (Nodes), which has no image and no VMs.
	Backend compute.Backend `yaml:"backend" json:"backend"`
}

// Nodes reports whether p is a GPU node pool: its members are machines that joined as GPU nodes
// (a Windows or Linux box with an NVIDIA card, running a Nomad client of its own, see docs/GPU.md),
// not Orchard VMs. The reconciler makes no VM for it; the roll call accepts exactly those nodes.
func (p Pool) Nodes() bool { return p.GPU != nil && p.GPU.Backend == compute.BackendCUDA }

// Selector is the labels a worker must carry to run p's VMs: WorkerSelector, plus the GPU label of
// a GPU pool, so a pool for the Mac's GPU never lands on a Mac without one, and the model folder's
// label of a private pool, so its VMs never land on a Mac with no model to share.
func (p Pool) Selector() map[string]string {
	if p.GPU == nil && p.PrivateModels == nil {
		return p.WorkerSelector
	}
	out := make(map[string]string, len(p.WorkerSelector)+2)
	for k, v := range p.WorkerSelector {
		out[k] = v
	}
	if p.GPU != nil {
		out[compute.LabelBackend] = string(p.GPU.Backend)
	}
	if p.PrivateModels != nil {
		out[WorkerLabelPrivateModels] = "true"
	}
	return out
}

// PoolEnvironments is Pool.Environments.
type PoolEnvironments struct {
	// Allow lists the repositories a job's environment image may come from: an exact repository
	// ("ghcr.io/acme/builder") or a prefix ending in "/" ("ghcr.io/acme/"), each with an explicit
	// registry host. The job still has to pin its image by digest.
	Allow []string `yaml:"allow,omitempty" json:"allow,omitempty"`
}

// PoolToolchains is Pool.Toolchains.
type PoolToolchains struct {
	Enabled bool `yaml:"enabled" json:"enabled"`
}

// Bounds is how many of p's VMs each matching worker runs: at least min, at most max.
func (p Pool) Bounds() (min, max int) {
	if p.MaxPerWorker == nil {
		return p.PerWorker, p.PerWorker
	}
	if p.MinPerWorker != nil {
		min = *p.MinPerWorker
	}
	return min, *p.MaxPerWorker
}

// Elastic reports whether p's VM count follows demand (see Bounds).
func (p Pool) Elastic() bool {
	min, max := p.Bounds()
	return min != max
}

// FallbackNone is the Pool.Fallback value that keeps a pool's jobs in that pool.
const FallbackNone = "none"

// FallbackFor resolves p.Fallback against the spec: the pool p's unplaceable jobs move to, or ""
// for none. Only a shared pool falls back, only to another shared pool, and only to one with the
// same guest OS: a Linux pool's job never runs on macOS (or the other way round), it waits for a
// VM of its own pool (an elastic pool scales up for it) or fails saying why. A sealed pool's jobs
// run under different isolation and on the control plane's own Nomad client, and a GPU node pool
// (Nodes) runs no broker and is no VM grove made, so nothing falls back into either. Nothing falls
// back by default.
func (s *Spec) FallbackFor(p Pool) string {
	if p.Isolated() || p.CloudNodes() || p.Fallback == "" || p.Fallback == FallbackNone {
		return ""
	}
	for _, q := range s.Pools {
		if q.Name == p.Fallback && q.Name != p.Name && !q.Isolated() && !q.Machines() && q.MacOS() == p.MacOS() {
			return q.Name
		}
	}
	return ""
}

// nodesFallback reports whether p names a GPU or cloud node pool (Machines) as its fallback, which
// FallbackFor ignores: a redispatch carries the first dispatch's payload, and that pool runs no broker.
func (s *Spec) nodesFallback(p Pool) bool {
	for _, q := range s.Pools {
		if q.Name == p.Fallback && q.Machines() {
			return true
		}
	}
	return false
}

// crossOSFallback reports whether p names a fallback pool of another guest OS, which FallbackFor
// ignores (an earlier grove moved Linux jobs to macOS).
func (s *Spec) crossOSFallback(p Pool) bool {
	for _, q := range s.Pools {
		if q.Name == p.Fallback && q.MacOS() != p.MacOS() {
			return true
		}
	}
	return false
}

// MacOSPool is the name of the pool whose VMs are macOS guests; every other pool is Linux.
const MacOSPool = "macos"

// Guest OS values of Pool.OS.
const (
	OSMacOS = "macos"
	OSLinux = "linux"
)

// MacOS reports whether p's VMs are macOS guests: the macos pool, or any pool with os: macos.
func (p Pool) MacOS() bool {
	if p.OS != "" {
		return p.OS == OSMacOS
	}
	return p.Name == MacOSPool
}

// HostXcodeConfig describes the Xcode application that Orchard mounts from a host into a macOS
// guest at /Volumes/My Shared Files/grove-xcode.app.
type HostXcodeConfig struct {
	// Path is the app to share. Optional: unset it is DefaultHostXcodePath, the only value
	// accepted, because that is the app a worker's xcode label (WorkerLabelXcode) describes.
	Path string `yaml:"path,omitempty" json:"path,omitempty"`
	// BuildVersion, optional, shares Xcode only from Macs whose Xcode is exactly this
	// ProductBuildVersion; other Macs run the pool's VMs without Xcode.
	BuildVersion string `yaml:"buildVersion,omitempty" json:"buildVersion,omitempty"`
	// Components, optional, names Xcode components Apple ships outside Xcode.app (so sharing the
	// app does not bring them), e.g. MetalToolchain. A shared VM that mounts Xcode downloads each
	// one it lacks as it starts, with `xcodebuild -downloadComponent` through the worker's broker
	// proxy. Best effort: a failed download is logged and the VM still takes jobs.
	Components []string `yaml:"components,omitempty" json:"components,omitempty"`
	// Platforms, optional, names simulator platforms (iOS, watchOS, tvOS, visionOS) whose
	// runtime a shared VM that mounts Xcode downloads before it takes jobs, with `xcodebuild
	// -downloadPlatform` through the worker's broker proxy: simulator runtimes are guest-local,
	// so sharing the app brings none, and a job user cannot install one (it needs root). Best
	// effort, like components: a failed download is logged and the VM still takes jobs.
	Platforms []string `yaml:"platforms,omitempty" json:"platforms,omitempty"`
}

// PrivateModelsConfig names the models a pool's private jobs may use and the server that runs
// them, all inside PrivateModelsPath on each worker Mac.
type PrivateModelsConfig struct {
	// Models are directory names under PrivateModelsPath, one per model.
	Models []string `yaml:"models" json:"models"`
	// Server is the OpenAI-compatible model server program, relative to PrivateModelsPath (a
	// self-contained environment there, e.g. "mlx/bin/mlx_lm.server"). It takes --host, --port,
	// --model and --log-level.
	Server string `yaml:"server" json:"server"`
}

// PrivateModelsPath is the one host directory a worker Mac shares with private jobs' guests,
// read-only, as "grove-models": a fixed place outside every home directory, so a model share can
// never carry a host secret.
const PrivateModelsPath = "/Users/Shared/grove-models"

// PrivateModelsShare is the share's name: the guest sees it at /Volumes/My Shared Files/grove-models.
const PrivateModelsShare = "grove-models"

// DefaultHostXcodePath is the Xcode a worker Mac shares with its VMs, and the one its
// WorkerLabelXcode label reports.
const DefaultHostXcodePath = "/Applications/Xcode.app"

// WorkerLabelXcode is the Orchard worker label (key) whose value is the ProductBuildVersion of the
// Xcode installed on that Mac, set by the worker wrapper each time it starts. Absent: no Xcode.
const WorkerLabelXcode = "xcode"

// WorkerLabelPrivateModels is the Orchard worker label (key) a Mac carries, with the value "true",
// while PrivateModelsPath holds something, set by the worker wrapper each time it starts. A pool
// with privateModels runs only on such a Mac (Pool.Selector).
const WorkerLabelPrivateModels = "private-models"

// Built-in per-job Nomad resource defaults (MHz / MiB) used when a pool doesn't set
// jobCPU/jobMemory in fleet.yaml. Deliberately modest — enough for a typical CI/agent script
// without reserving so much of a pool VM's capacity that few jobs can run concurrently on it.
const (
	DefaultJobCPU    uint64 = 500  // MHz
	DefaultJobMemory uint64 = 1024 // MiB
)

// JobCPUOrDefault returns p.JobCPU if set, else DefaultJobCPU.
func (p Pool) JobCPUOrDefault() uint64 {
	if p.JobCPU > 0 {
		return p.JobCPU
	}
	return DefaultJobCPU
}

// JobMemoryOrDefault returns p.JobMemory if set, else DefaultJobMemory.
func (p Pool) JobMemoryOrDefault() uint64 {
	if p.JobMemory > 0 {
		return p.JobMemory
	}
	return DefaultJobMemory
}

// Spec is the whole fleet.yaml.
type Spec struct {
	Pools []Pool `yaml:"pools" json:"pools"`
}

// VMImagesFor lists the VM images (Pool.Image) of every pool whose WorkerSelector the labels
// satisfy: what an Orchard worker with those labels pulls on its host. A nil labels map (a worker
// Orchard does not list yet) satisfies only pools with no selector.
func (s *Spec) VMImagesFor(labels map[string]string) []string {
	if s == nil {
		return nil
	}
	var images []string
	for _, p := range s.Pools {
		if p.Image != "" && labelsContain(labels, p.Selector()) {
			images = append(images, p.Image)
		}
	}
	return images
}

// Duration is a time.Duration that (un)marshals as "12h" in YAML/JSON.
type Duration time.Duration

func (d Duration) Std() time.Duration { return time.Duration(d) }

func (d Duration) MarshalText() ([]byte, error) { return []byte(time.Duration(d).String()), nil }

func (d *Duration) UnmarshalText(b []byte) error {
	if len(b) == 0 {
		*d = 0
		return nil
	}
	v, err := time.ParseDuration(string(b))
	if err != nil {
		return err
	}
	*d = Duration(v)
	return nil
}

// VMName is the deterministic name of the n-th VM of a pool on a worker.
func VMName(pool, worker string, n int) string {
	return pool + "-" + worker + "-" + itoa(n)
}

// ParseVMName is VMName's inverse: given a VM name grove could have generated, it recovers pool,
// worker, and n. It relies on pool names being restricted to a dash/dot-free alphabet (see
// Spec.Validate) so the first "-" unambiguously ends the pool component, while worker names may
// themselves contain dashes or dots (real-world hostnames like "my-macbook-pro.local"), so the
// *last* "-" is taken to end the worker component and start the trailing index.
//
// ok is false for anything that doesn't parse as "<pool>-<worker>-<n>" — including plain names
// with no "-" at all, or a worker component sitting between two adjacent "-"s that turns out to
// be empty.
func ParseVMName(name string) (pool, worker string, n int, ok bool) {
	i := strings.IndexByte(name, '-')
	if i < 0 || i == len(name)-1 {
		return "", "", 0, false
	}
	pool = name[:i]

	rest := name[i+1:]
	j := strings.LastIndexByte(rest, '-')
	if j <= 0 || j == len(rest)-1 {
		return "", "", 0, false
	}
	worker = rest[:j]

	n, err := strconv.Atoi(rest[j+1:])
	if err != nil {
		return "", "", 0, false
	}

	return pool, worker, n, true
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b [20]byte
	i := len(b)
	neg := n < 0
	if neg {
		n = -n
	}
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		b[i] = '-'
	}
	return string(b[i:])
}

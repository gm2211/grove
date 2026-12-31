package fleet

import (
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"unicode"

	"github.com/gm2211/grove/internal/compute"
	"github.com/gm2211/grove/internal/dispatch"
	"gopkg.in/yaml.v3"
)

// poolNameRE restricts pool names to lowercase letters/digits with no dashes or dots, so
// ParseVMName can unambiguously split a VM name "<pool>-<worker>-<n>" on the first "-" even
// though worker names (real hostnames) commonly contain both.
var poolNameRE = regexp.MustCompile(`^[a-z][a-z0-9]*$`)

var hostXcodeBuildVersionRE = regexp.MustCompile(`^[A-Za-z0-9]+$`)

// Load reads and validates a fleet.yaml spec from path.
func Load(path string) (*Spec, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}

	var spec Spec
	if err := yaml.Unmarshal(data, &spec); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}

	if err := spec.Validate(); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	logSpecWarnings(&spec)

	return &spec, nil
}

// Warnings lists things in the spec that are valid but probably not what its author meant.
//
// A pool's runnerImage that names no registry host: docker reads "grove-runner:studio-v1" as
// docker.io/library/grove-runner:studio-v1, which is almost never the image someone built locally
// or pushed to their own registry.
//
// A Linux pool's runnerImage that is a tag and not a digest: every job of the pool runs in it, and
// a build's `source` task holds the private-repo clone token there, so whoever can push to that
// repository decides what runs next to the token. A job's environment image has to be a digest
// already; grove's own default is one (dispatch.DefaultRunnerImage). A tag stays valid, since
// fleets use them, and is only warned about. The macos pool runs jobs natively, in no container.
//
// A pool whose workerSelector names one Mac (`host: <name>`): when that Mac sleeps, reboots or
// leaves, the pool has nowhere to run and its jobs wait or fail. grove needs no pin: it learns
// which Macs can get a pool's image (ImageHolds) and runs the pool on those that are up.
//
// preferWorkers, which an earlier grove read as a soft pin, is ignored: placement is dynamic.
func (s *Spec) Warnings() []string {
	var out []string
	for _, p := range s.Pools {
		if host, ok := p.WorkerSelector["host"]; ok {
			out = append(out, fmt.Sprintf(
				"pool %q: workerSelector pins it to one Mac (host: %s), so the pool stops whenever that Mac is away; drop it: grove runs the pool on every Mac that is up and can get its image, and learns which ones can",
				p.Name, host))
		}
		if p.Fallback != "" && p.Fallback != FallbackNone && s.crossOSFallback(p) {
			out = append(out, fmt.Sprintf(
				"pool %q: fallback %q is ignored: it runs another OS, and a job never runs on another OS than its pool's. Remove it; the pool's jobs wait for a VM of their own pool instead",
				p.Name, p.Fallback))
		}
		if p.Fallback != "" && p.Fallback != FallbackNone && s.nodesFallback(p) {
			out = append(out, fmt.Sprintf(
				"pool %q: fallback %q is ignored: it is a GPU node pool, which runs no credential broker on machines grove didn't make, so no job moves there. Remove it",
				p.Name, p.Fallback))
		}
		if len(p.PreferWorkers) > 0 {
			out = append(out, fmt.Sprintf(
				"pool %q: preferWorkers is ignored; grove places the pool's VMs on every Mac that is up and can get its image. Remove it",
				p.Name))
		}
		if strings.Contains(p.Image, "/") && !imagePinnedByDigest(p.Image) {
			// A name with no "/" is a local Tart VM, which no registry can repoint.
			out = append(out, fmt.Sprintf(
				"pool %q: image %q is a tag, which a push to that repository can point at another VM image; every new VM of the pool boots it, and the pool's jobs run inside. Pin it by digest once the pool is stable: <repository>@sha256:<digest>",
				p.Name, p.Image))
		}
		if p.RunnerImage == "" {
			continue
		}
		if !imageHasRegistryHost(p.RunnerImage) {
			out = append(out, fmt.Sprintf(
				"pool %q: runnerImage %q has no registry host, so docker pulls it from docker.io/library/ (write the full reference, e.g. ghcr.io/<owner>/%s)",
				p.Name, p.RunnerImage, p.RunnerImage))
		}
		if !p.MacOS() && !imagePinnedByDigest(p.RunnerImage) {
			out = append(out, fmt.Sprintf(
				"pool %q: runnerImage %q is a tag, which a push to that repository can point at another image; the pool's jobs, and a build's clone token, run in it. Pin it by digest: <repository>@sha256:<digest> (`docker buildx imagetools inspect %s` prints the digest)",
				p.Name, p.RunnerImage, p.RunnerImage))
		}
	}
	return out
}

// imageDigestRE is the digest that pins an image reference.
var imageDigestRE = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// imagePinnedByDigest reports whether image names its content: "<repository>[:tag]@sha256:<hex>".
// Docker pulls by the digest and ignores a tag written before it.
func imagePinnedByDigest(image string) bool {
	_, digest, found := strings.Cut(image, "@")
	return found && imageDigestRE.MatchString(digest)
}

// imageHasRegistryHost is docker's own rule: the first path component is a registry host when it
// holds a "." or ":" or is "localhost".
func imageHasRegistryHost(image string) bool {
	host, _, found := strings.Cut(image, "/")
	return found && (strings.ContainsAny(host, ".:") || host == "localhost")
}

// warnedSpec remembers the warnings already logged, because the fleet loop reloads fleet.yaml on
// every tick and a standing warning should be logged once.
var warnedSpec sync.Map

func logSpecWarnings(s *Spec) {
	for _, w := range s.Warnings() {
		if _, seen := warnedSpec.LoadOrStore(w, true); !seen {
			slog.Warn("fleet spec: " + w)
		}
	}
}

// Validate checks Spec invariants: unique pool names, perWorker >= 1, image set.
func (s *Spec) Validate() error {
	seen := make(map[string]bool, len(s.Pools))

	for i, p := range s.Pools {
		if p.Name == "" {
			return fmt.Errorf("pools[%d]: name is required", i)
		}

		if !poolNameRE.MatchString(p.Name) {
			return fmt.Errorf(
				"pool %q: name must match %s (lowercase letters/digits only, no dashes or dots) "+
					"so VM names \"<pool>-<worker>-<n>\" can be parsed back unambiguously",
				p.Name, poolNameRE.String(),
			)
		}

		if p.Name == "default" || p.Name == "all" {
			// A shared pool's VMs register in a Nomad node pool of the pool's name, and Nomad keeps
			// these two for itself.
			return fmt.Errorf("pool %q: name is reserved by Nomad's node pools; pick another", p.Name)
		}

		if seen[p.Name] {
			return fmt.Errorf("duplicate pool name %q", p.Name)
		}
		seen[p.Name] = true

		if p.CloudNodes() {
			// A cloud node pool: no VMs, so no image or VM sizing; its members are added with
			// `grove cloud add`.
			if err := validatePoolCloud(p); err != nil {
				return fmt.Errorf("pool %q: %w", p.Name, err)
			}
			continue
		}

		if p.Nodes() {
			// A GPU node pool: no VMs, so no image or VM sizing; its members join as GPU nodes.
			if err := validatePoolGPU(p); err != nil {
				return fmt.Errorf("pool %q: %w", p.Name, err)
			}
			continue
		}

		if p.Image == "" {
			return fmt.Errorf("pool %q: image is required", p.Name)
		}

		if p.MaxPerWorker != nil {
			min, max := p.Bounds()
			if max < 1 || min < 0 || min > max {
				return fmt.Errorf("pool %q: need 0 <= minPerWorker <= maxPerWorker and maxPerWorker >= 1, got %d..%d", p.Name, min, max)
			}
			if min != max && p.Isolated() {
				return fmt.Errorf("pool %q: a sealed pool can't be elastic (its jobs' load isn't visible per VM); set perWorker instead", p.Name)
			}
		} else if p.MinPerWorker != nil {
			return fmt.Errorf("pool %q: minPerWorker needs maxPerWorker", p.Name)
		} else if p.PerWorker < 1 {
			return fmt.Errorf("pool %q: perWorker must be >= 1, got %d", p.Name, p.PerWorker)
		}

		if p.Environments != nil {
			if p.MacOS() {
				return fmt.Errorf("pool %q: environments is not supported on the macOS pool (it has no containers)", p.Name)
			}
			if p.Isolated() {
				return fmt.Errorf("pool %q: environments is not supported on a sealed pool", p.Name)
			}
			if len(p.Environments.Allow) == 0 {
				return fmt.Errorf("pool %q: environments.allow needs at least one repository or prefix", p.Name)
			}
			for _, entry := range p.Environments.Allow {
				if err := dispatch.ValidateAllowEntry(entry); err != nil {
					return fmt.Errorf("pool %q: environments.%w", p.Name, err)
				}
			}
		}

		if p.Toolchains != nil {
			if !p.MacOS() {
				return fmt.Errorf("pool %q: toolchains is only supported on the macOS pool (Linux pools use environments)", p.Name)
			}
			if p.Isolated() {
				return fmt.Errorf("pool %q: toolchains is not supported on a sealed pool", p.Name)
			}
		}

		switch p.OS {
		case "", OSMacOS, OSLinux:
		default:
			return fmt.Errorf("pool %q: os must be %q or %q, got %q", p.Name, OSMacOS, OSLinux, p.OS)
		}
		if p.Name == MacOSPool && p.OS == OSLinux {
			return fmt.Errorf("pool %q: the pool named macos runs macOS guests; name a Linux pool something else", p.Name)
		}

		if p.GPU != nil {
			if err := validatePoolGPU(p); err != nil {
				return fmt.Errorf("pool %q: %w", p.Name, err)
			}
		}

		if p.HostXcode != nil {
			if !p.MacOS() {
				return fmt.Errorf("pool %q: hostXcode is only supported on a macOS pool", p.Name)
			}
			if err := validateHostXcode(*p.HostXcode); err != nil {
				return fmt.Errorf("pool %q: %w", p.Name, err)
			}
		}

		if p.AllowDockerSocket {
			// The docker socket gave every job root on the guest, past the in-guest fence that
			// keeps jobs off home networks.
			return fmt.Errorf("pool %q: allowDockerSocket is no longer supported (it gave jobs root on the VM, past the network fence); remove it from fleet.yaml", p.Name)
		}
		switch p.Network {
		case "", NetworkShared, NetworkIsolated, NetworkOffline:
		default:
			return fmt.Errorf("pool %q: network must be %q, %q or %q, got %q", p.Name, NetworkShared, NetworkIsolated, NetworkOffline, p.Network)
		}
		if p.PrivateModels != nil {
			if err := validatePrivateModels(p); err != nil {
				return fmt.Errorf("pool %q: %w", p.Name, err)
			}
		}
	}

	for _, p := range s.Pools {
		switch {
		case p.Fallback == "" || p.Fallback == FallbackNone:
		case p.Fallback == p.Name:
			return fmt.Errorf("pool %q: fallback can't be the pool itself", p.Name)
		case !seen[p.Fallback]:
			return fmt.Errorf("pool %q: fallback pool %q doesn't exist", p.Name, p.Fallback)
		case s.crossOSFallback(p), s.nodesFallback(p):
			// Ignored with a warning (Warnings), so an older fleet.yaml still loads.
		case s.FallbackFor(p) == "":
			return fmt.Errorf("pool %q: fallback needs two shared (not isolated) pools", p.Name)
		}
	}

	return nil
}

var (
	privateModelNameRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
	privateServerRE    = regexp.MustCompile(`^[A-Za-z0-9_-][A-Za-z0-9._-]*(/[A-Za-z0-9_-][A-Za-z0-9._-]*)*$`)
)

// validatePrivateModels: private models only in an offline macOS pool, plain model names, and a
// server path inside the share.
func validatePrivateModels(p Pool) error {
	if !p.Offline() || !p.MacOS() {
		return fmt.Errorf("privateModels needs a network: %s macOS pool", NetworkOffline)
	}
	if len(p.PrivateModels.Models) == 0 {
		return fmt.Errorf("privateModels.models names no model")
	}
	for _, m := range p.PrivateModels.Models {
		if !privateModelNameRE.MatchString(m) || m == "." || m == ".." {
			return fmt.Errorf("privateModels.models: %q is not a plain directory name", m)
		}
	}
	if !privateServerRE.MatchString(p.PrivateModels.Server) {
		return fmt.Errorf("privateModels.server must be a plain path inside %s", PrivateModelsPath)
	}
	return nil
}

func validateHostXcode(config HostXcodeConfig) error {
	if config.Path == "" {
		return validateHostXcodeExtras(config)
	}
	if !filepath.IsAbs(config.Path) || filepath.Clean(config.Path) != config.Path {
		return fmt.Errorf("hostXcode.path must be a clean absolute .app path")
	}
	if filepath.Ext(config.Path) != ".app" {
		return fmt.Errorf("hostXcode.path must end in .app")
	}
	// The worker shares whatever directory this names with every guest of the pool: keep it to an
	// application bundle, never a home directory or anything else that could hold host secrets.
	if filepath.Dir(config.Path) != "/Applications" || len(config.Path) <= len("/Applications/.app") {
		return fmt.Errorf("hostXcode.path must be an .app directly under /Applications")
	}
	for _, r := range config.Path {
		if r == ':' || r == ',' || unicode.IsControl(r) {
			return fmt.Errorf("hostXcode.path must not contain colons, commas, or control characters")
		}
	}
	// A worker advertises the build of DefaultHostXcodePath only, so sharing any other app would
	// run guests on a build the label doesn't describe.
	if config.Path != DefaultHostXcodePath {
		return fmt.Errorf("hostXcode.path must be %s (the Xcode each Mac advertises with its %q worker label), or omitted", DefaultHostXcodePath, WorkerLabelXcode)
	}
	return validateHostXcodeExtras(config)
}

// validatePoolGPU checks a pool's gpu block. A macOS VM reaches its Mac's GPU through
// Virtualization.framework's paravirtualized Metal device, so metal goes with a shared macOS pool.
// CUDA needs an NVIDIA card no Mac has, so it never goes with a VM pool.
// validatePoolCloud checks a cloud node pool (Pool.Cloud): Linux containers on machines grove
// doesn't trust, so nothing that needs a VM, the broker or a trusted host.
func validatePoolCloud(p Pool) error {
	switch {
	case p.MacOS():
		return fmt.Errorf("cloud pools run Linux cloud nodes, not macOS")
	case p.GPU != nil:
		return fmt.Errorf("a cloud pool can't also be a gpu pool")
	case p.Image != "":
		return fmt.Errorf("cloud pools have no image: their members are cloud nodes, not VMs")
	case p.Isolated():
		return fmt.Errorf("cloud pools are not sealed pools; leave network unset")
	case p.PerWorker != 0 || p.MaxPerWorker != nil || p.MinPerWorker != nil:
		return fmt.Errorf("cloud pools have no VMs, so no perWorker/minPerWorker/maxPerWorker")
	case p.Toolchains != nil || p.HostXcode != nil:
		return fmt.Errorf("toolchains and hostXcode are macOS settings")
	case p.Fallback != "" && p.Fallback != FallbackNone:
		return fmt.Errorf("a cloud pool's jobs never move to another pool; remove fallback")
	case len(p.WorkerSelector) > 0:
		return fmt.Errorf("cloud pools run on cloud nodes, not worker Macs; remove workerSelector")
	}
	if p.Environments != nil {
		for _, entry := range p.Environments.Allow {
			if err := dispatch.ValidateAllowEntry(entry); err != nil {
				return fmt.Errorf("environments.%w", err)
			}
		}
	}
	return nil
}

func validatePoolGPU(p Pool) error {
	switch p.GPU.Backend {
	case compute.BackendMetal:
		if !p.MacOS() {
			return fmt.Errorf("gpu.backend metal needs a macOS pool (os: macos): only a macOS guest gets the Mac's GPU")
		}
		if p.Isolated() {
			return fmt.Errorf("gpu is not supported on a sealed pool")
		}
	case compute.BackendCUDA:
		// A pool of GPU nodes: machines that joined with `grove setup --gpu-node`, each a Nomad
		// client of its own running jobs in containers with the GPU passed in.
		switch {
		case p.MacOS():
			return fmt.Errorf("gpu.backend cuda runs on Linux GPU nodes (WSL2 on Windows), not macOS")
		case p.Image != "":
			return fmt.Errorf("gpu.backend cuda pools have no image: their members are GPU nodes that joined, not VMs")
		case p.Isolated():
			return fmt.Errorf("gpu is not supported on a sealed pool")
		case p.PerWorker != 0 || p.MaxPerWorker != nil || p.MinPerWorker != nil:
			return fmt.Errorf("gpu.backend cuda pools have no VMs, so no perWorker/minPerWorker/maxPerWorker")
		case p.Toolchains != nil || p.HostXcode != nil:
			return fmt.Errorf("toolchains and hostXcode are macOS settings")
		}
		if p.Environments != nil {
			for _, entry := range p.Environments.Allow {
				if err := dispatch.ValidateAllowEntry(entry); err != nil {
					return fmt.Errorf("environments.%w", err)
				}
			}
		}
	default:
		return fmt.Errorf("gpu.backend must be %q or %q, got %q", compute.BackendMetal, compute.BackendCUDA, p.GPU.Backend)
	}
	return nil
}

// maxHostXcodeComponents bounds hostXcode.components: each is a download at every VM start.
const maxHostXcodeComponents = 8

// validateHostXcodeExtras checks hostXcode's optional buildVersion and components. A component
// name goes into the guest's startup script and onto xcodebuild's command line there, so it is
// letters and digits only, like the build version.
func validateHostXcodeExtras(config HostXcodeConfig) error {
	if len(config.Components) > maxHostXcodeComponents {
		return fmt.Errorf("hostXcode.components lists more than %d components", maxHostXcodeComponents)
	}
	seen := map[string]bool{}
	for _, c := range config.Components {
		if !hostXcodeBuildVersionRE.MatchString(c) {
			return fmt.Errorf("hostXcode.components entries must contain only ASCII letters and digits (e.g. MetalToolchain)")
		}
		if seen[c] {
			return fmt.Errorf("hostXcode.components lists %q twice", c)
		}
		seen[c] = true
	}
	seenPlatform := map[string]bool{}
	for _, p := range config.Platforms {
		if !hostXcodePlatforms[p] {
			return fmt.Errorf("hostXcode.platforms entries must be one of iOS, watchOS, tvOS, visionOS, got %q", p)
		}
		if seenPlatform[p] {
			return fmt.Errorf("hostXcode.platforms lists %q twice", p)
		}
		seenPlatform[p] = true
	}
	return validateHostXcodeBuild(config.BuildVersion)
}

// hostXcodePlatforms is the closed set `xcodebuild -downloadPlatform` takes: each name goes
// into the guest's startup script.
var hostXcodePlatforms = map[string]bool{"iOS": true, "watchOS": true, "tvOS": true, "visionOS": true}

// validateHostXcodeBuild checks hostXcode.buildVersion, which is optional.
func validateHostXcodeBuild(build string) error {
	if build != "" && !hostXcodeBuildVersionRE.MatchString(build) {
		return fmt.Errorf("hostXcode.buildVersion must contain only ASCII letters and digits")
	}
	return nil
}

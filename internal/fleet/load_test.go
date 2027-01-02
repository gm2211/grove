package fleet

import (
	"github.com/gm2211/grove/internal/compute"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeTempSpec(t *testing.T, content string) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), "fleet.yaml")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	return path
}

func TestLoad_Valid(t *testing.T) {
	path := writeTempSpec(t, `
pools:
  - name: linux
    image: ghcr.io/example/linux:latest
    perWorker: 1
    cpu: 4
    memory: 8192
  - name: macos
    image: ghcr.io/example/macos:latest
    perWorker: 2
`)

	spec, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	if len(spec.Pools) != 2 {
		t.Fatalf("want 2 pools, got %d", len(spec.Pools))
	}

	if spec.Pools[0].Name != "linux" || spec.Pools[0].CPU != 4 {
		t.Errorf("unexpected pool[0]: %+v", spec.Pools[0])
	}
}

func TestLoad_JobCPUAndJobMemory(t *testing.T) {
	path := writeTempSpec(t, `
pools:
  - name: linux
    image: ghcr.io/example/linux:latest
    perWorker: 1
    jobCPU: 1500
    jobMemory: 3072
    runnerImage: registry.example.test/grove/custom-runner:v1
  - name: macos
    image: ghcr.io/example/macos:latest
    perWorker: 1
`)

	spec, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	if spec.Pools[0].JobCPU != 1500 || spec.Pools[0].JobMemory != 3072 {
		t.Errorf("unexpected pool[0] jobCPU/jobMemory: %+v", spec.Pools[0])
	}
	if spec.Pools[0].RunnerImage != "registry.example.test/grove/custom-runner:v1" {
		t.Errorf("RunnerImage = %q", spec.Pools[0].RunnerImage)
	}
	if got := spec.Pools[0].JobCPUOrDefault(); got != 1500 {
		t.Errorf("JobCPUOrDefault() = %d, want the explicit 1500", got)
	}
	if got := spec.Pools[0].JobMemoryOrDefault(); got != 3072 {
		t.Errorf("JobMemoryOrDefault() = %d, want the explicit 3072", got)
	}

	// pool[1] (macos) didn't set jobCPU/jobMemory — should fall back to the built-in defaults.
	if got := spec.Pools[1].JobCPUOrDefault(); got != DefaultJobCPU {
		t.Errorf("JobCPUOrDefault() = %d, want the default %d", got, DefaultJobCPU)
	}
	if got := spec.Pools[1].JobMemoryOrDefault(); got != DefaultJobMemory {
		t.Errorf("JobMemoryOrDefault() = %d, want the default %d", got, DefaultJobMemory)
	}
}

func TestLoad_HostXcode(t *testing.T) {
	path := writeTempSpec(t, `
pools:
  - name: macos
    image: ghcr.io/example/macos:latest
    perWorker: 1
    hostXcode:
      path: /Applications/Xcode.app
      buildVersion: 17A123
`)

	spec, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	got := spec.Pools[0].HostXcode
	if got == nil || got.Path != "/Applications/Xcode.app" || got.BuildVersion != "17A123" {
		t.Fatalf("unexpected hostXcode config: %+v", got)
	}
}

// hostXcode needs neither a path nor a build: each Mac shares the Xcode it has.
func TestLoad_HostXcodeNeedsNoPathOrBuild(t *testing.T) {
	path := writeTempSpec(t, `
pools:
  - name: macos
    image: ghcr.io/example/macos:latest
    perWorker: 1
    hostXcode: {}
`)
	spec, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got := spec.Pools[0].HostXcode; got == nil || got.Path != "" || got.BuildVersion != "" {
		t.Fatalf("unexpected hostXcode config: %+v", got)
	}
}

// Workers advertise the build of /Applications/Xcode.app only, so no other app may be shared.
func TestSpecValidate_HostXcodePathMustBeTheAdvertisedXcode(t *testing.T) {
	spec := Spec{Pools: []Pool{{
		Name: "macos", Image: "image", PerWorker: 1,
		HostXcode: &HostXcodeConfig{Path: "/Applications/Xcode_27.app"},
	}}}
	if err := spec.Validate(); err == nil || !strings.Contains(err.Error(), "/Applications/Xcode.app") {
		t.Fatalf("Validate() error = %v, want the path restriction", err)
	}
}

func TestSpecValidate_HostXcodeOnlyOnMacOSPool(t *testing.T) {
	spec := Spec{Pools: []Pool{{
		Name: "linux", Image: "image", PerWorker: 1,
		HostXcode: &HostXcodeConfig{Path: "/Applications/Xcode.app", BuildVersion: "17A123"},
	}}}
	if err := spec.Validate(); err == nil || !strings.Contains(err.Error(), "only supported on a macOS pool") {
		t.Fatalf("Validate() error = %v, want macos-pool restriction", err)
	}
}

func TestSpecValidate_HostXcodePath(t *testing.T) {
	tests := []struct {
		name string
		path string
	}{
		{name: "relative", path: "Applications/Xcode.app"},
		{name: "not app", path: "/Applications/Xcode"},
		{name: "traversal", path: "/Applications/../Xcode.app"},
		{name: "unclean", path: "/Applications//Xcode.app"},
		{name: "colon", path: "/Applications/Xcode:27.app"},
		{name: "comma", path: "/Applications/Xcode,27.app"},
		{name: "control", path: "/Applications/Xcode\x7f.app"},
		{name: "newline", path: "/Applications/Xcode\n.app"},
		// Shared with every guest: only an application bundle, never a home or system directory.
		{name: "home", path: "/Users/giulio/Xcode.app"},
		{name: "nested", path: "/Applications/Tools/Xcode.app"},
		{name: "root", path: "/Xcode.app"},
		{name: "bare suffix", path: "/Applications/.app"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			spec := Spec{Pools: []Pool{{
				Name: "macos", Image: "image", PerWorker: 1,
				HostXcode: &HostXcodeConfig{Path: tt.path, BuildVersion: "17A123"},
			}}}
			if err := spec.Validate(); err == nil {
				t.Fatalf("Validate() accepted hostXcode path %q", tt.path)
			}
		})
	}
}

func TestSpecValidate_HostXcodeBuildVersion(t *testing.T) {
	// No pin is allowed: each host then shares whatever build it has.
	unpinned := Spec{Pools: []Pool{{
		Name: "macos", Image: "image", PerWorker: 1,
		HostXcode: &HostXcodeConfig{Path: "/Applications/Xcode.app"},
	}}}
	if err := unpinned.Validate(); err != nil {
		t.Fatalf("Validate() refused a hostXcode with no build pin: %v", err)
	}
	for _, buildVersion := range []string{"17A.123", "17A:123", "17A123\n"} {
		t.Run(buildVersion, func(t *testing.T) {
			spec := Spec{Pools: []Pool{{
				Name: "macos", Image: "image", PerWorker: 1,
				HostXcode: &HostXcodeConfig{Path: "/Applications/Xcode.app", BuildVersion: buildVersion},
			}}}
			if err := spec.Validate(); err == nil {
				t.Fatalf("Validate() accepted build version %q", buildVersion)
			}
		})
	}
}

func TestLoad_DuplicatePoolNames(t *testing.T) {
	path := writeTempSpec(t, `
pools:
  - name: linux
    image: a
    perWorker: 1
  - name: linux
    image: b
    perWorker: 1
`)

	if _, err := Load(path); err == nil {
		t.Fatal("want error for duplicate pool names, got nil")
	}
}

func TestLoad_PerWorkerZero(t *testing.T) {
	path := writeTempSpec(t, `
pools:
  - name: linux
    image: a
    perWorker: 0
`)

	if _, err := Load(path); err == nil {
		t.Fatal("want error for perWorker < 1, got nil")
	}
}

func TestLoad_MissingImage(t *testing.T) {
	path := writeTempSpec(t, `
pools:
  - name: linux
    perWorker: 1
`)

	if _, err := Load(path); err == nil {
		t.Fatal("want error for missing image, got nil")
	}
}

func TestLoad_MissingName(t *testing.T) {
	path := writeTempSpec(t, `
pools:
  - image: a
    perWorker: 1
`)

	if _, err := Load(path); err == nil {
		t.Fatal("want error for missing pool name, got nil")
	}
}

func TestLoad_PoolNameWithDash_Rejected(t *testing.T) {
	// Pool names must be dash/dot-free so ParseVMName can split a VM name
	// "<pool>-<worker>-<n>" on the first "-" unambiguously, even though worker names (real
	// hostnames) commonly contain dashes.
	path := writeTempSpec(t, `
pools:
  - name: mac-os
    image: a
    perWorker: 1
`)

	if _, err := Load(path); err == nil {
		t.Fatal("want error for pool name containing a dash, got nil")
	}
}

func TestLoad_PoolNameWithDot_Rejected(t *testing.T) {
	path := writeTempSpec(t, `
pools:
  - name: mac.os
    image: a
    perWorker: 1
`)

	if _, err := Load(path); err == nil {
		t.Fatal("want error for pool name containing a dot, got nil")
	}
}

func TestLoad_PoolNameUppercase_Rejected(t *testing.T) {
	path := writeTempSpec(t, `
pools:
  - name: MacOS
    image: a
    perWorker: 1
`)

	if _, err := Load(path); err == nil {
		t.Fatal("want error for uppercase pool name, got nil")
	}
}

func TestLoad_PoolNameAlphanumeric_Accepted(t *testing.T) {
	path := writeTempSpec(t, `
pools:
  - name: macos2
    image: a
    perWorker: 1
`)

	if _, err := Load(path); err != nil {
		t.Fatalf("want alphanumeric pool name accepted, got: %v", err)
	}
}

func TestLoad_MissingFile(t *testing.T) {
	if _, err := Load(filepath.Join(t.TempDir(), "does-not-exist.yaml")); err == nil {
		t.Fatal("want error for missing file, got nil")
	}
}

func TestFallbackFor(t *testing.T) {
	linux := Pool{Name: "linux", Image: "l", PerWorker: 1}
	macos := Pool{Name: "macos", Image: "m", PerWorker: 1}
	sealedMac := macos
	sealedMac.Network = NetworkIsolated
	off := linux
	off.Fallback = FallbackNone
	toMac := linux
	toMac.Fallback = "macos"
	linux2 := Pool{Name: "linuxb", Image: "l", PerWorker: 1}
	toLinux := linux
	toLinux.Fallback = "linuxb"
	cuda := Pool{Name: "cuda", GPU: &PoolGPU{Backend: compute.BackendCUDA}}
	toCUDA := linux
	toCUDA.Fallback = "cuda"

	for _, tt := range []struct {
		name  string
		pools []Pool
		pool  Pool
		want  string
	}{
		{"nothing falls back by default", []Pool{linux, macos}, linux, ""},
		{"macos has no default fallback", []Pool{linux, macos}, macos, ""},
		{"a linux job never moves to macos, even when asked", []Pool{toMac, macos}, toMac, ""},
		{"linux to another linux pool", []Pool{toLinux, linux2, macos}, toLinux, "linuxb"},
		{"turned off", []Pool{off, macos}, off, ""},
		{"never into a GPU node pool", []Pool{toCUDA, cuda}, toCUDA, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			spec := &Spec{Pools: tt.pools}
			if err := spec.Validate(); err != nil {
				t.Fatal(err)
			}
			if got := spec.FallbackFor(tt.pool); got != tt.want {
				t.Fatalf("FallbackFor(%s) = %q, want %q", tt.pool.Name, got, tt.want)
			}
		})
	}
}

func TestWarnings_CrossOSFallbackIsIgnored(t *testing.T) {
	spec := &Spec{Pools: []Pool{{Name: "linux", Image: "l", PerWorker: 1, Fallback: "macos"}, {Name: "macos", Image: "m", PerWorker: 1}}}
	if err := spec.Validate(); err != nil {
		t.Fatalf("an older fleet.yaml with fallback: macos must still load: %v", err)
	}
	var found bool
	for _, w := range spec.Warnings() {
		found = found || strings.Contains(w, `fallback "macos" is ignored`)
	}
	if !found {
		t.Errorf("warnings = %q", spec.Warnings())
	}
}

func TestValidate_FallbackMustExist(t *testing.T) {
	spec := &Spec{Pools: []Pool{{Name: "linux", Image: "l", PerWorker: 1, Fallback: "windows"}}}
	if err := spec.Validate(); err == nil {
		t.Fatal("a fallback naming a missing pool must be rejected")
	}
}

func TestLoad_NomadReservedPoolNames(t *testing.T) {
	for _, name := range []string{"default", "all"} {
		spec := Spec{Pools: []Pool{{Name: name, Image: "a", PerWorker: 1}}}
		if err := spec.Validate(); err == nil || !strings.Contains(err.Error(), "reserved") {
			t.Errorf("pool %q: Validate() = %v, want the name refused", name, err)
		}
	}
}

func TestLoad_Environments(t *testing.T) {
	spec, err := Load(writeTempSpec(t, `
pools:
  - name: linux
    image: ghcr.io/example/linux:latest
    perWorker: 1
    environments:
      allow:
        - ghcr.io/acme/
        - registry.example.com:5000/team/builder
`))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got := spec.Pools[0].Environments; got == nil || len(got.Allow) != 2 || got.Allow[0] != "ghcr.io/acme/" {
		t.Errorf("environments = %+v", got)
	}
}

func TestLoad_EnvironmentsRefused(t *testing.T) {
	for name, pool := range map[string]string{
		"macos pool":    "name: macos\n    image: x\n    perWorker: 1\n    environments:\n      allow: [ghcr.io/acme/]",
		"sealed pool":   "name: linux\n    image: x\n    perWorker: 1\n    network: isolated\n    environments:\n      allow: [ghcr.io/acme/]",
		"empty allow":   "name: linux\n    image: x\n    perWorker: 1\n    environments:\n      allow: []",
		"no registry":   "name: linux\n    image: x\n    perWorker: 1\n    environments:\n      allow: [acme/builder]",
		"tag":           "name: linux\n    image: x\n    perWorker: 1\n    environments:\n      allow: ['ghcr.io/acme/b:1']",
		"digest":        "name: linux\n    image: x\n    perWorker: 1\n    environments:\n      allow: ['ghcr.io/acme/b@sha256:0000000000000000000000000000000000000000000000000000000000000000']",
		"bare registry": "name: linux\n    image: x\n    perWorker: 1\n    environments:\n      allow: [ghcr.io/]",
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := Load(writeTempSpec(t, "pools:\n  - "+pool+"\n")); err == nil {
				t.Fatal("Load accepted it")
			}
		})
	}
}

func TestLoad_Toolchains(t *testing.T) {
	spec, err := Load(writeTempSpec(t, `
pools:
  - name: macos
    image: ghcr.io/example/macos:latest
    perWorker: 1
    toolchains:
      enabled: true
`))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got := spec.Pools[0].Toolchains; got == nil || !got.Enabled {
		t.Errorf("toolchains = %+v", got)
	}
}

func TestLoad_ToolchainsRefused(t *testing.T) {
	for name, pool := range map[string]string{
		"linux pool":         "name: linux\n    image: x\n    perWorker: 1\n    toolchains:\n      enabled: true",
		"sealed macos":       "name: macos\n    image: x\n    perWorker: 1\n    network: isolated\n    toolchains:\n      enabled: true",
		"macos environments": "name: macos\n    image: x\n    perWorker: 1\n    toolchains:\n      enabled: true\n    environments:\n      allow: [ghcr.io/acme/]",
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := Load(writeTempSpec(t, "pools:\n  - "+pool+"\n")); err == nil {
				t.Fatal("Load accepted it")
			}
		})
	}
}

func TestSpecValidate_HostXcodeComponents(t *testing.T) {
	spec := func(components ...string) Spec {
		return Spec{Pools: []Pool{{
			Name: "macos", Image: "image", PerWorker: 1,
			HostXcode: &HostXcodeConfig{Components: components},
		}}}
	}
	ok := spec("MetalToolchain")
	if err := ok.Validate(); err != nil {
		t.Fatalf("Validate() refused components: %v", err)
	}
	// A name reaches the guest's startup script and xcodebuild's command line.
	for _, bad := range [][]string{
		{"Metal Toolchain"}, {"$(id)"}, {"-downloadAllPlatforms"}, {""}, {"a;b"},
		{"MetalToolchain", "MetalToolchain"},
		{"a", "b", "c", "d", "e", "f", "g", "h", "i"},
	} {
		refused := spec(bad...)
		if err := refused.Validate(); err == nil {
			t.Errorf("Validate() accepted components %q", bad)
		}
	}
}

func TestSpecValidate_HostXcodePlatforms(t *testing.T) {
	spec := func(platforms ...string) Spec {
		return Spec{Pools: []Pool{{
			Name: "macos", Image: "image", PerWorker: 1,
			HostXcode: &HostXcodeConfig{Platforms: platforms},
		}}}
	}
	ok := spec("iOS", "watchOS")
	if err := ok.Validate(); err != nil {
		t.Fatalf("Validate() refused platforms: %v", err)
	}
	for _, bad := range [][]string{{"ios"}, {"$(id)"}, {""}, {"iOS", "iOS"}, {"macOS"}} {
		refused := spec(bad...)
		if err := refused.Validate(); err == nil {
			t.Errorf("Validate() accepted platforms %q", bad)
		}
	}
}

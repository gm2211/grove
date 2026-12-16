package cli

import (
	"context"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gm2211/grove/internal/config"
	"github.com/gm2211/grove/internal/dispatch"
	"github.com/gm2211/grove/internal/fleet"
	"github.com/gm2211/grove/internal/orchard"
	"github.com/gm2211/grove/internal/server"
)

// fakeNomadHosts answers lookupNomadHost from a fixed table for the rest of the test.
func fakeNomadHosts(t *testing.T, hosts map[string][]net.IP) {
	t.Helper()
	prev := lookupNomadHost
	lookupNomadHost = func(_ context.Context, _, host string) ([]net.IP, error) {
		if ips, ok := hosts[host]; ok {
			return ips, nil
		}
		return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
	}
	t.Cleanup(func() { lookupNomadHost = prev })
}

// The guests resolve only through public resolvers, so they get the Nomad host's address, never
// its name; and no VM gets a tailnet key any more, configured or not.
func TestFleetOptionsCarryConfiguredNomadRPCAddress(t *testing.T) {
	fakeNomadHosts(t, map[string][]net.IP{"nomad.cp.example": {net.ParseIP("fd7a:115c:a1e0::60"), net.ParseIP("100.101.229.60")}})
	options, err := fleetOptions(&config.Config{
		Nomad:     config.Endpoint{URL: "https://nomad.cp.example:4646"},
		Tailscale: config.TailscaleConfig{AuthKey: "tskey-test"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if options.NomadRPCAddress != "100.101.229.60:4647" {
		t.Errorf("NomadRPCAddress = %q, want 100.101.229.60:4647", options.NomadRPCAddress)
	}
	if options.TailscaleAuthKey != "" {
		t.Errorf("TailscaleAuthKey = %q, want none", options.TailscaleAuthKey)
	}
	if _, err := fleetOptions(&config.Config{Nomad: config.Endpoint{URL: "https://gone.example:4646"}}); err == nil {
		t.Error("an unresolvable Nomad host must stop the tick, not fall back to the name")
	}
}

func TestFleetOptionsNodeTokensOnlyWithNomadToken(t *testing.T) {
	options, err := fleetOptions(&config.Config{Nomad: config.Endpoint{URL: "http://127.0.0.1:4646"}})
	if err != nil {
		t.Fatal(err)
	}
	if options.NodeTokens != nil {
		t.Error("NodeTokens set without a nomad.token; ACLs are off, so VMs must not get node tokens")
	}

	options, err = fleetOptions(&config.Config{Nomad: config.Endpoint{URL: "http://127.0.0.1:4646", Token: "mgmt"}})
	if err != nil {
		t.Fatal(err)
	}
	if options.NodeTokens == nil {
		t.Error("NodeTokens nil with a nomad.token; VMs could not drain themselves under ACLs")
	}
}

func writeIsolatedFleet(t *testing.T, pool string) string {
	t.Helper()
	fleetPath := filepath.Join(t.TempDir(), "fleet.yaml")
	spec := `
pools:
  - name: ` + pool + `
    image: ghcr.io/example/linux:latest
    perWorker: 1
    cpu: 4
    memory: 8192
    network: isolated
`
	if err := os.WriteFile(fleetPath, []byte(spec), 0o600); err != nil {
		t.Fatal(err)
	}
	return fleetPath
}

// A sealed pool needs nothing from the tailnet: no auth key, and no tailnet address for Nomad.
func TestFleetReconcileLoop_IsolatedPool_CreatesOnceThenNoOp(t *testing.T) {
	oc := &fakeReconcileOrchard{workers: []orchard.Worker{{Name: "mac1", Labels: map[string]string{fleet.WorkerLabelOffline: fleet.WorkerOfflineVersion}, Capabilities: []string{fleet.WorkerCapabilityGuestPasswordRotation}}}}
	cfg := &config.Config{
		Fleet: writeIsolatedFleet(t, "linux"),
		Nomad: config.Endpoint{URL: "http://100.64.0.1:4646"},
	}
	loop := newFleetReconcileLoop(cfg, oc, &server.FleetReconcileStatus{})

	loop.tick(context.Background())
	if oc.createCalls != 1 || !oc.vms[0].Softnet {
		t.Fatalf("first tick should create one Softnet VM, got creates=%d vms=%+v", oc.createCalls, oc.vms)
	}
	if loop.warnedBlocked != "" {
		t.Fatalf("pool should not be blocked, got %q", loop.warnedBlocked)
	}

	loop.tick(context.Background())
	if oc.createCalls != 1 || oc.deleteCalls != 0 {
		t.Fatalf("second tick should be a no-op, got creates=%d deletes=%d", oc.createCalls, oc.deleteCalls)
	}
}

// A sealed macOS pool gets a Softnet VM with the host blocked, like a Linux one.
func TestFleetReconcileLoop_IsolatedMacOSPool_GetsSealedVM(t *testing.T) {
	oc := &fakeReconcileOrchard{workers: []orchard.Worker{{Name: "mac1", Labels: map[string]string{fleet.WorkerLabelOffline: fleet.WorkerOfflineVersion}, Capabilities: []string{fleet.WorkerCapabilityGuestPasswordRotation}}}}
	cfg := &config.Config{Fleet: writeIsolatedFleet(t, "macos"), Nomad: config.Endpoint{URL: "http://100.64.0.10:4646"}}
	loop := newFleetReconcileLoop(cfg, oc, &server.FleetReconcileStatus{})

	loop.tick(context.Background())
	if oc.createCalls != 1 || !oc.vms[0].Softnet || loop.warnedBlocked != "" {
		t.Fatalf("an isolated macOS pool should get one sealed VM, got creates=%d vms=%+v blocked=%q", oc.createCalls, oc.vms, loop.warnedBlocked)
	}
	if strings.Contains(oc.vms[0].StartupScript, "100.64.0.10") {
		t.Fatalf("sealed macOS VM was pointed at Nomad:\n%s", oc.vms[0].StartupScript)
	}
}

// A sealed macOS VM runs one job and is then deleted (Apple allows two macOS VMs per Mac), so its
// pool gets one slot per VM whatever its sizing, and its jobs are driven as darwin.
func TestPoolConfigs_SealedMacOSPool(t *testing.T) {
	pools, err := poolConfigs(&config.Config{Fleet: writeIsolatedFleet(t, "macos")}) // cpu 4, memory 8192
	if err != nil {
		t.Fatalf("poolConfigs: %v", err)
	}
	if len(pools) != 1 || !pools[0].Isolated || pools[0].Slots != 1 || pools[0].OS != "darwin" {
		t.Fatalf("pools = %+v, want one isolated darwin pool with 1 slot", pools)
	}
	if got := sealedVMSlots(fleet.Pool{Name: "macos", Network: fleet.NetworkIsolated, CPU: 16, Memory: 65536}); got != 1 {
		t.Errorf("a big sealed macOS VM gets %d slots, want 1", got)
	}
	if got := sealedVMSlots(fleet.Pool{Name: "macos", Network: fleet.NetworkShared, CPU: 16, Memory: 65536}); got != 0 {
		t.Errorf("a shared macOS pool gets %d slots, want 0 (Nomad counts its jobs)", got)
	}
}

func TestPoolConfigs_SealedPoolSlots(t *testing.T) {
	cfg := &config.Config{Fleet: writeIsolatedFleet(t, "linux")} // cpu 4, memory 8192
	pools, err := poolConfigs(cfg)
	if err != nil {
		t.Fatalf("poolConfigs: %v", err)
	}
	// Spare CPU and memory must never permit co-tenancy.
	if len(pools) != 1 || !pools[0].Isolated || pools[0].Slots != 1 || pools[0].OS != "linux" {
		t.Fatalf("pools = %+v, want one isolated linux pool with one slot", pools)
	}
	if got := sealedVMSlots(fleet.Pool{Network: fleet.NetworkIsolated, CPU: 1, Memory: 256}); got != 1 {
		t.Errorf("a tiny sealed VM gets %d slots, want at least 1", got)
	}
	if got := sealedVMSlots(fleet.Pool{Network: fleet.NetworkShared, CPU: 4, Memory: 8192}); got != 0 {
		t.Errorf("a shared pool gets %d slots, want 0 (Nomad counts its jobs)", got)
	}
}

// TestPoolConfigs_ThreadsJobCPUAndMemoryFromFleetSpec is the regression test for the
// hardcoded-job-resources defect: EnsureJobs used to always render every job at the templates'
// fixed 2000 MHz/4096 MiB fallback because poolConfigs never read fleet.yaml's jobCPU/jobMemory.
// It must now populate dispatch.PoolConfig.CPU/Memory from the pool's configured (or defaulted)
// job sizing.
func TestPoolConfigs_ThreadsJobCPUAndMemoryFromFleetSpec(t *testing.T) {
	fleetPath := filepath.Join(t.TempDir(), "fleet.yaml")
	spec := `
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
`
	if err := os.WriteFile(fleetPath, []byte(spec), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := &config.Config{Fleet: fleetPath}
	pools, err := poolConfigs(cfg)
	if err != nil {
		t.Fatalf("poolConfigs: %v", err)
	}
	if len(pools) != 2 {
		t.Fatalf("got %d pools, want 2", len(pools))
	}

	byName := map[string]int{}
	for i, p := range pools {
		byName[p.Name] = i
	}

	linux := pools[byName["linux"]]
	if linux.CPU != 1500 || linux.Memory != 3072 {
		t.Errorf("linux pool = %+v, want CPU=1500 Memory=3072 (explicit fleet.yaml values)", linux)
	}
	if linux.RunnerImage != "registry.example.test/grove/custom-runner:v1" {
		t.Errorf("linux runner image = %q", linux.RunnerImage)
	}

	// macos didn't set jobCPU/jobMemory — poolConfigs must still populate the built-in defaults
	// (not leave them at 0, which would fall through to the *template's* different 2000/4096
	// default instead of grove's own 500/1024 per-job default).
	macos := pools[byName["macos"]]
	if macos.CPU != 500 || macos.Memory != 1024 {
		t.Errorf("macos pool = %+v, want the built-in defaults CPU=500 Memory=1024", macos)
	}
	if macos.RunnerImage != dispatch.DefaultRunnerImage {
		t.Errorf("macos runner image = %q, want default %q", macos.RunnerImage, dispatch.DefaultRunnerImage)
	}
}

func TestPoolConfigs_NoFleetConfigured(t *testing.T) {
	pools, err := poolConfigs(&config.Config{})
	if err != nil {
		t.Fatalf("poolConfigs: %v", err)
	}
	if pools != nil {
		t.Errorf("pools = %+v, want nil when cfg.Fleet is unset", pools)
	}
}

// fakeReconcileOrchard is a minimal in-memory orchard.Client for fleetReconcileLoop tests: it
// actually stores what CreateVM/DeleteVM are given (mirroring what the real Orchard controller
// would report back on the next ListVMs) so a second Plan/Apply against the same fake sees the
// created VM and doesn't recreate it — that idempotency is exactly what these tests are proving
// `grove serve`'s reconcile loop now gives operators.
type fakeReconcileOrchard struct {
	mu sync.Mutex

	workers []orchard.Worker
	vms     []orchard.VM

	createCalls int
	deleteCalls int
}

func (f *fakeReconcileOrchard) ListWorkers(context.Context) ([]orchard.Worker, error) {
	return f.workers, nil
}

func (f *fakeReconcileOrchard) PauseWorker(context.Context, string) error  { return nil }
func (f *fakeReconcileOrchard) ResumeWorker(context.Context, string) error { return nil }

func (f *fakeReconcileOrchard) ListVMs(context.Context) ([]orchard.VM, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]orchard.VM, len(f.vms))
	copy(out, f.vms)
	return out, nil
}

func (f *fakeReconcileOrchard) GetVM(_ context.Context, name string) (*orchard.VM, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, vm := range f.vms {
		if vm.Name == name {
			cp := vm
			return &cp, nil
		}
	}
	return nil, errors.New("fakeReconcileOrchard: vm not found")
}

func (f *fakeReconcileOrchard) CreateVM(_ context.Context, spec orchard.VMSpec) (*orchard.VM, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.createCalls++
	vm := orchard.VM{
		Name: spec.Name,
		// Status "running" (rather than Orchard's real "pending" while a VM is still being
		// scheduled) so specDrifted compares CPU/Memory immediately instead of skipping them —
		// see internal/fleet/reconcile.go's specDrifted doc comment. That's what lets the second
		// Plan() in these tests see "already up to date" instead of missing a real drift check.
		Status:          "running",
		Image:           spec.Image,
		Worker:          spec.Worker,
		CPU:             spec.CPU,
		Memory:          spec.Memory,
		DiskSize:        spec.DiskSize,
		Labels:          spec.Labels,
		RestartPolicy:   spec.RestartPolicy,
		StartupScript:   spec.StartupScript,
		ShutdownScript:  spec.ShutdownScript,
		ShutdownTimeout: spec.ShutdownTimeout,
		TTL:             spec.TTL,
		Softnet:         spec.Softnet,
		SoftnetBlock:    spec.SoftnetBlock,
		Headless:        spec.Headless, NoAudio: spec.NoAudio, NoClipboard: spec.NoClipboard,
	}
	f.vms = append(f.vms, vm)
	return &vm, nil
}

func (f *fakeReconcileOrchard) DeleteVM(_ context.Context, name, expectedUID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deleteCalls++
	for i, vm := range f.vms {
		if vm.Name == name {
			f.vms = append(f.vms[:i], f.vms[i+1:]...)
			break
		}
	}
	return nil
}

func (f *fakeReconcileOrchard) Exec(context.Context, string, []string, orchard.ExecOptions) (orchard.ExecSession, error) {
	return nil, errors.New("fakeReconcileOrchard: Exec not implemented")
}

func (f *fakeReconcileOrchard) Ping(context.Context) error { return nil }

// TestFleetReconcileLoop_CreatesOnceThenNoOp is the regression test for the fix itself: this is
// exactly the shape of the gap ARCHITECTURE.md's "Recycling / hygiene" step 3 promises and
// `grove serve` never delivered — a pool wants 1 VM per worker, one worker is online, so the
// first tick must create it; the second tick, seeing the VM Orchard now reports back, must be a
// no-op rather than creating a duplicate.
func TestFleetReconcileLoop_CreatesOnceThenNoOp(t *testing.T) {
	fleetPath := filepath.Join(t.TempDir(), "fleet.yaml")
	spec := `
pools:
  - name: macos
    image: ghcr.io/example/synth:latest
    network: shared
    perWorker: 1
    cpu: 4
    memory: 4096
`
	if err := os.WriteFile(fleetPath, []byte(spec), 0o600); err != nil {
		t.Fatal(err)
	}

	oc := &fakeReconcileOrchard{workers: []orchard.Worker{{Name: "mac1", Capabilities: []string{fleet.WorkerCapabilityGuestPasswordRotation}}}}
	cfg := &config.Config{Fleet: fleetPath, Nomad: config.Endpoint{URL: "http://100.101.229.60:4646"}}
	status := &server.FleetReconcileStatus{}

	loop := newFleetReconcileLoop(cfg, oc, status)

	loop.tick(context.Background())
	if oc.createCalls != 1 {
		t.Fatalf("after first tick: createCalls = %d, want 1", oc.createCalls)
	}
	if oc.deleteCalls != 0 {
		t.Fatalf("after first tick: deleteCalls = %d, want 0", oc.deleteCalls)
	}
	if !strings.Contains(oc.vms[0].StartupScript, `servers = ["100.101.229.60:4647"]`) {
		t.Fatalf("serve reconciler did not write the configured Nomad RPC endpoint to the macOS client:\n%s", oc.vms[0].StartupScript)
	}

	loop.tick(context.Background())
	if oc.createCalls != 1 {
		t.Fatalf("after second tick: createCalls = %d, want 1 (already up to date, no new create)", oc.createCalls)
	}
	if oc.deleteCalls != 0 {
		t.Fatalf("after second tick: deleteCalls = %d, want 0", oc.deleteCalls)
	}
}

// TestFleetReconcileLoop_MissingFleetSpec_SkipsTickWithoutPanicking guards the "don't crash the
// API/UI" requirement: a tick against an unreadable/invalid fleet.yaml must not panic and must
// not touch Orchard at all — it's skipped, logged once, and retried on the next tick.
func TestFleetReconcileLoop_MissingFleetSpec_SkipsTickWithoutPanicking(t *testing.T) {
	oc := &fakeReconcileOrchard{}
	cfg := &config.Config{Fleet: filepath.Join(t.TempDir(), "does-not-exist.yaml")}
	status := &server.FleetReconcileStatus{}

	loop := newFleetReconcileLoop(cfg, oc, status)
	loop.tick(context.Background())

	if oc.createCalls != 0 || oc.deleteCalls != 0 {
		t.Fatalf("expected no orchard calls for an unreadable fleet spec, got creates=%d deletes=%d", oc.createCalls, oc.deleteCalls)
	}
}

// `grove serve` bounds header reads and idle connections, and must never bound a whole response:
// following a job's logs is one response that lasts as long as the job.
func TestAPIServerTimeouts(t *testing.T) {
	srv := newAPIServer("127.0.0.1:0", http.NotFoundHandler())
	if srv.ReadHeaderTimeout <= 0 || srv.ReadHeaderTimeout > time.Minute {
		t.Errorf("ReadHeaderTimeout = %v, want set and short", srv.ReadHeaderTimeout)
	}
	if srv.IdleTimeout <= 0 {
		t.Errorf("IdleTimeout = %v, want set", srv.IdleTimeout)
	}
	if srv.WriteTimeout != 0 || srv.ReadTimeout != 0 {
		t.Errorf("WriteTimeout = %v, ReadTimeout = %v: either would cut a followed log stream", srv.WriteTimeout, srv.ReadTimeout)
	}

	// A peer that connects and never finishes its headers is dropped at the header timeout.
	srv.ReadHeaderTimeout = 100 * time.Millisecond
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go srv.Serve(l)
	defer srv.Close()
	conn, err := net.Dial("tcp", l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.Write([]byte("GET / HTTP/1.1\r\nHost: x\r\n")); err != nil {
		t.Fatal(err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	buf := make([]byte, 512)
	for {
		if _, err := conn.Read(buf); err != nil {
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				t.Fatal("the server kept a connection that never finished its headers")
			}
			return // closed by the server
		}
	}
}

func TestOfflinePoolsDefaultAndTemplateDrift(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fleet.yaml")
	if err := os.WriteFile(path, []byte(`pools:
  - {name: linux, image: example.test/base, perWorker: 1}
  - {name: macos, image: example.test/mac, perWorker: 1, network: ""}
  - {name: legacy, image: example.test/linux, perWorker: 1, network: shared}
`), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{Fleet: path}
	pools, err := poolConfigs(cfg)
	if err != nil || len(pools) != 2 {
		t.Fatalf("expected only two eligible pools, got %d, %v", len(pools), err)
	}
	for _, p := range pools {
		if !p.Isolated || p.Slots != 1 || p.Name == "legacy" {
			t.Fatalf("unexpected pool %s", p.Name)
		}
		f := sandboxRunFlags{pool: p.Name, os: p.OS, slots: 1, image: p.RunnerImage, cpu: p.CPU, memory: p.Memory}
		if err := validateSandboxPool(f, pools); err != nil {
			t.Fatal(err)
		}
		for _, change := range []func(*sandboxRunFlags){
			func(f *sandboxRunFlags) { f.slots++ }, func(f *sandboxRunFlags) { f.pool = "legacy" },
			func(f *sandboxRunFlags) { f.image = "other" }, func(f *sandboxRunFlags) { f.cpu++ },
			func(f *sandboxRunFlags) { f.memory++ }, func(f *sandboxRunFlags) { f.os = "other" },
		} {
			stale := f
			change(&stale)
			if validateSandboxPool(stale, pools) == nil {
				t.Fatalf("stale template accepted: %+v", stale)
			}
		}
	}
	if err := os.WriteFile(path, []byte("pools: [{name: linux, image: test, perWorker: 1, network: invalid}]"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := poolConfigs(cfg); err == nil {
		t.Fatal("accepted malformed fleet")
	}
}

func TestNomadRequiresACLAndMutualTLS(t *testing.T) {
	ep := config.Endpoint{URL: "https://nomad.example", Token: "fixture-only", CACert: "ca", ClientCert: "client", ClientKey: "ck", NodeCert: "node", NodeKey: "nk"}
	if err := requireNomadSecurity(ep); err != nil {
		t.Fatal(err)
	}
	for _, remove := range []func(*config.Endpoint){
		func(e *config.Endpoint) { e.URL = "http://nomad.example" },
		func(e *config.Endpoint) { e.Token = "" }, func(e *config.Endpoint) { e.CACert = "" },
		func(e *config.Endpoint) { e.ClientCert = "" }, func(e *config.Endpoint) { e.ClientKey = "" },
		func(e *config.Endpoint) { e.NodeCert = "" }, func(e *config.Endpoint) { e.NodeKey = "" },
	} {
		bad := ep
		remove(&bad)
		if requireNomadSecurity(bad) == nil {
			t.Fatal("incomplete Nomad configuration accepted")
		}
	}
}

func TestPoolConfigsNoCloudTemplates(t *testing.T) {
	f := filepath.Join(t.TempDir(), "fleet.yaml")
	if err := os.WriteFile(f, []byte("pools:\n  - name: cloud\n    cloud: {}\n  - name: linux\n    image: example.invalid/linux\n    perWorker: 1\n    cpu: 4\n    memory: 8192\n"), 0600); err != nil {
		t.Fatal(err)
	}
	pools, err := poolConfigs(&config.Config{Fleet: f})
	if err != nil {
		t.Fatal(err)
	}
	if len(pools) != 1 || pools[0].Name != "linux" || !pools[0].Isolated {
		t.Fatal("cloud node registered or VM default changed")
	}
}

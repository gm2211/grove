package install

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gm2211/grove/internal/config"
	"github.com/gm2211/grove/internal/fleet"
	"github.com/gm2211/grove/internal/nomad"
	"github.com/gm2211/grove/internal/orchard"
	"github.com/gm2211/grove/internal/pki"
	"github.com/gm2211/grove/internal/registryauth"
)

// newHangingListener accepts TCP connections and never responds, so tests can verify doctor's
// HTTP checks give up on their own timeout instead of blocking forever.
func newHangingListener() (net.Listener, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			// Hold the connection open without ever writing a response.
			go func(c net.Conn) {
				buf := make([]byte, 1)
				_, _ = c.Read(buf)
			}(conn)
		}
	}()
	return ln, nil
}

func findResult(t *testing.T, results []CheckResult, name string) CheckResult {
	t.Helper()
	for _, r := range results {
		if r.Name == name {
			return r
		}
	}
	t.Fatalf("no CheckResult named %q in %+v", name, results)
	return CheckResult{}
}

func TestRunDoctor_HTTPChecksAgainstHTTPTestServers(t *testing.T) {
	healthy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer healthy.Close()

	unhealthy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer unhealthy.Close()

	cfg := &config.Config{
		Orchard: config.Endpoint{URL: healthy.URL, Token: "tok"},
		Nomad:   config.Endpoint{URL: unhealthy.URL},
		Server:  config.ServerConfig{URL: "http://127.0.0.1:1", Token: "tok"}, // nothing listening: connection refused
	}
	opts := Options{Home: t.TempDir(), GOOS: "darwin", LookPath: alwaysFailLookPath, Exists: alwaysFalseExists}

	results := RunDoctor(context.Background(), NewFakeRunner(), opts, cfg)

	if r := findResult(t, results, "orchard-controller"); !r.OK {
		t.Errorf("expected orchard-controller check to pass against a 200 server, got %+v", r)
	}
	if r := findResult(t, results, "nomad"); r.OK {
		t.Errorf("expected nomad check to fail against a 503 server, got %+v", r)
	}
	if r := findResult(t, results, "grove-server"); r.OK {
		t.Errorf("expected grove-server check to fail against an unreachable address, got %+v", r)
	}
}

func TestRunDoctor_UsesAuthenticatedServiceClients(t *testing.T) {
	const orchardToken = "orchard-secret"
	const nomadToken = "nomad-secret"
	var orchardAuth, nomadAuth string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/":
			orchardAuth = r.Header.Get("Authorization")
			if orchardAuth != "Basic "+base64.StdEncoding.EncodeToString([]byte("svc:"+orchardToken)) {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.WriteHeader(http.StatusOK)
		case "/v1/status/leader":
			nomadAuth = r.Header.Get("X-Nomad-Token")
			if nomadAuth != nomadToken {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			_, _ = w.Write([]byte(`"127.0.0.1:4647"`))
		case "/v1/nodes":
			_, _ = w.Write([]byte("[]"))
		case "/api/v1/healthz":
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	cfg := &config.Config{
		Orchard: config.Endpoint{URL: srv.URL, Token: "svc:" + orchardToken},
		Nomad:   config.Endpoint{URL: srv.URL, Token: nomadToken},
		Server:  config.ServerConfig{URL: srv.URL},
	}
	opts := Options{Home: t.TempDir(), GOOS: "darwin", LookPath: alwaysFailLookPath, Exists: alwaysFalseExists}
	results := RunDoctor(context.Background(), NewFakeRunner(), opts, cfg)

	for _, name := range []string{"orchard-controller", "nomad"} {
		if r := findResult(t, results, name); !r.OK {
			t.Fatalf("expected authenticated %s check to pass, got %+v", name, r)
		} else if strings.Contains(r.Detail, orchardToken) || strings.Contains(r.Detail, nomadToken) {
			t.Errorf("%s detail leaked a token: %q", name, r.Detail)
		}
	}
	if orchardAuth == "" || nomadAuth == "" {
		t.Fatalf("expected both authenticated probes; orchard=%q nomad=%q", orchardAuth, nomadAuth)
	}
}

func TestRunDoctor_NoConfigReportsRemediation(t *testing.T) {
	opts := Options{Home: t.TempDir(), GOOS: "darwin", LookPath: alwaysFailLookPath, Exists: alwaysFalseExists}
	results := RunDoctor(context.Background(), NewFakeRunner(), opts, nil)
	r := findResult(t, results, "config")
	if r.OK {
		t.Error("expected the config check to fail when cfg is nil")
	}
	if r.Remediation == "" {
		t.Error("expected a remediation hint when config.yaml is missing")
	}
}

func TestRunDoctor_NeverHangs(t *testing.T) {
	// A server that accepts the connection but never responds must not make doctor hang past its
	// per-check timeout.
	ln, err := newHangingListener()
	if err != nil {
		t.Fatalf("newHangingListener: %v", err)
	}
	defer ln.Close()

	cfg := &config.Config{Server: config.ServerConfig{URL: "http://" + ln.Addr().String()}}
	opts := Options{Home: t.TempDir(), GOOS: "darwin", LookPath: alwaysFailLookPath, Exists: alwaysFalseExists}

	done := make(chan struct{})
	go func() {
		RunDoctor(context.Background(), NewFakeRunner(), opts, cfg)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(15 * time.Second):
		t.Fatal("RunDoctor did not return within 15s against a hanging server")
	}
}

// fakeNomadNode is the minimal shape checkMacOSCPUFingerprint cares about, from both the
// /v1/nodes list-stub and /v1/node/<id> full-node responses (internal/nomad.Client.ListNodes
// calls both per node, plus /v1/node/<id>/allocations).
type fakeNomadNode struct {
	ID        string
	Name      string
	NodeClass string
	cpuMHz    int64
	Status    string
	Meta      map[string]string
}

// newFakeNomadServer serves just enough of the Nomad HTTP API (/v1/nodes, /v1/node/<id>,
// /v1/node/<id>/allocations) for internal/nomad.Client.ListNodes to work against it, so
// checkMacOSCPUFingerprint can be tested without a real Nomad cluster.
func newFakeNomadServer(t *testing.T, nodes []fakeNomadNode) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/nodes", func(w http.ResponseWriter, r *http.Request) {
		stubs := make([]map[string]any, 0, len(nodes))
		for _, n := range nodes {
			stubs = append(stubs, map[string]any{"ID": n.ID, "Name": n.Name, "NodeClass": n.NodeClass})
		}
		_ = json.NewEncoder(w).Encode(stubs)
	})
	for _, n := range nodes {
		n := n
		mux.HandleFunc("/v1/node/"+n.ID, func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ID":        n.ID,
				"Name":      n.Name,
				"NodeClass": n.NodeClass,
				"Status":    n.Status,
				"Meta":      n.Meta,
				"NodeResources": map[string]any{
					"Cpu":    map[string]any{"CpuShares": n.cpuMHz},
					"Memory": map[string]any{"MemoryMB": 8192},
				},
			})
		})
		mux.HandleFunc("/v1/node/"+n.ID+"/allocations", func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode([]any{})
		})
	}
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func TestCheckMacOSCPUFingerprint_WarnsOnLowCompute(t *testing.T) {
	srv := newFakeNomadServer(t, []fakeNomadNode{
		{ID: "n1", Name: "macos-mac1-0", NodeClass: "macos", cpuMHz: 24}, // the real observed defect
		{ID: "n2", Name: "linux-worker1-0", NodeClass: "linux", cpuMHz: 24},
	})
	cfg := &config.Config{Nomad: config.Endpoint{URL: srv.URL}}

	r := checkMacOSCPUFingerprint(context.Background(), cfg)
	if r.OK {
		t.Fatalf("expected the check to fail on a 24 MHz macOS fingerprint, got %+v", r)
	}
	if !strings.Contains(r.Detail, "macos-mac1-0") {
		t.Errorf("detail = %q, want it to name the offending node", r.Detail)
	}
	if strings.Contains(r.Detail, "linux-worker1-0") {
		t.Errorf("detail = %q, should not flag a non-macos node even with a low fingerprint", r.Detail)
	}
}

func TestCheckMacOSCPUFingerprint_WarnsOnZeroComputeAnyClass(t *testing.T) {
	srv := newFakeNomadServer(t, []fakeNomadNode{
		{ID: "n1", Name: "linux-studio-0", NodeClass: "linux", cpuMHz: 0}, // arm64 Linux, no MHz
		{ID: "n2", Name: "linux-x86-0", NodeClass: "linux", cpuMHz: 48000},
	})
	cfg := &config.Config{Nomad: config.Endpoint{URL: srv.URL}}

	r := checkMacOSCPUFingerprint(context.Background(), cfg)
	if r.OK || !strings.Contains(r.Detail, "linux-studio-0(cpu.totalcompute=0)") {
		t.Fatalf("expected the check to flag the zero-compute linux node, got %+v", r)
	}
	if strings.Contains(r.Detail, "linux-x86-0") {
		t.Errorf("detail = %q, should not flag a healthy node", r.Detail)
	}
}

func TestCheckMacOSCPUFingerprint_OKWhenHealthy(t *testing.T) {
	srv := newFakeNomadServer(t, []fakeNomadNode{
		{ID: "n1", Name: "macos-mac1-0", NodeClass: "macos", cpuMHz: 36000},
	})
	cfg := &config.Config{Nomad: config.Endpoint{URL: srv.URL}}

	r := checkMacOSCPUFingerprint(context.Background(), cfg)
	if !r.OK {
		t.Errorf("expected OK for a healthy 36000 MHz fingerprint, got %+v", r)
	}
}

func TestCheckMacOSCPUFingerprint_SkippedWithoutNomadConfig(t *testing.T) {
	r := checkMacOSCPUFingerprint(context.Background(), &config.Config{})
	if !r.OK {
		t.Errorf("expected the check to skip (OK) when nomad isn't configured, got %+v", r)
	}
}

func TestRunDoctor_IncludesMacOSCPUFingerprintCheck(t *testing.T) {
	srv := newFakeNomadServer(t, []fakeNomadNode{
		{ID: "n1", Name: "macos-mac1-0", NodeClass: "macos", cpuMHz: 24},
	})
	cfg := &config.Config{Nomad: config.Endpoint{URL: srv.URL}}
	opts := Options{Home: t.TempDir(), GOOS: "darwin", LookPath: alwaysFailLookPath, Exists: alwaysFalseExists}

	results := RunDoctor(context.Background(), NewFakeRunner(), opts, cfg)
	r := findResult(t, results, "macos-cpu-fingerprint")
	if r.OK {
		t.Errorf("expected macos-cpu-fingerprint to fail against the fake low-compute node, got %+v", r)
	}
}

// TestRunDoctor_ReportsUntrustedRequiredTapWithRemediation covers the doctor half of the brew-trust
// fix: a tap that's tapped on this machine but not trusted (e.g. after a Homebrew upgrade adds the
// trust gate under an already-tapped openai/tools) must show up as a failing check with the exact
// `brew trust <tap>` remediation command, matching the message Homebrew itself prints when refusing
// to load a formula from an untrusted tap.
func TestRunDoctor_ReportsUntrustedRequiredTapWithRemediation(t *testing.T) {
	r := NewFakeRunner()
	scriptTapInfo(r, "openai/tools", true, false)
	scriptTapInfo(r, "cirruslabs/cli", false, false)
	scriptTapInfo(r, "hashicorp/tap", false, false)
	opts := Options{Home: t.TempDir(), GOOS: "darwin", LookPath: alwaysFailLookPath, Exists: alwaysFalseExists}

	results := RunDoctor(context.Background(), r, opts, nil)
	got := findResult(t, results, "brew-trust:openai/tools")
	if got.OK {
		t.Error("expected the untrusted openai/tools tap to fail the check")
	}
	if got.Remediation != "brew trust openai/tools" {
		t.Errorf("Remediation = %q, want the exact `brew trust openai/tools` command", got.Remediation)
	}

	for _, r := range results {
		if r.Name == "brew-trust:cirruslabs/cli" || r.Name == "brew-trust:hashicorp/tap" {
			t.Errorf("a tap that was never tapped on this machine should not be reported, got %+v", r)
		}
	}
}

// TestRunDoctor_SkipsTapTrustChecksOnNonDarwin makes sure doctor doesn't try to shell out to `brew`
// (which doesn't exist) when run on Linux.
func TestRunDoctor_SkipsTapTrustChecksOnNonDarwin(t *testing.T) {
	r := NewFakeRunner()
	opts := Options{Home: t.TempDir(), GOOS: "linux", LookPath: alwaysFailLookPath, Exists: alwaysFalseExists}

	results := RunDoctor(context.Background(), r, opts, nil)
	for _, res := range results {
		if len(res.Name) >= len("brew-trust:") && res.Name[:len("brew-trust:")] == "brew-trust:" {
			t.Errorf("did not expect any brew-trust check on non-darwin, got %+v", res)
		}
	}
	if r.CalledWith("env HOMEBREW_NO_AUTO_UPDATE=1 HOMEBREW_NO_INSTALL_FROM_API=1 brew tap-info --json=v1 openai/tools") {
		t.Error("no brew command should run on non-darwin")
	}
}

// writeFleetYAML writes a minimal valid fleet.yaml with one pool pulling image, returning its path.
func writeFleetYAML(t *testing.T, dir, image string) string {
	t.Helper()
	path := filepath.Join(dir, "fleet.yaml")
	content := "pools:\n  - name: macos\n    image: " + image + "\n    perWorker: 1\n"
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	return path
}

// pullAs answers every anonymous pull probe with access, recording the images asked about.
func pullAs(access registryauth.PullAccess, asked *[]string) func(context.Context, string) (registryauth.PullAccess, error) {
	return func(_ context.Context, image string) (registryauth.PullAccess, error) {
		if asked != nil {
			*asked = append(*asked, image)
		}
		if access == registryauth.PullUnknown {
			return access, errors.New("network down")
		}
		return access, nil
	}
}

// TestRunDoctor_WarnsOnUnauthenticatedGHCRImages: fleet.yaml pulling a ghcr.io image that ghcr.io
// won't serve anonymously, with no login on this machine, fails registry-login as a failure only
// the person can fix (re-running the install changes nothing), naming the image and the routes.
func TestRunDoctor_WarnsOnUnauthenticatedGHCRImages(t *testing.T) {
	home := t.TempDir()
	fleetPath := writeFleetYAML(t, home, "ghcr.io/gm2211/grove-macos-worker:latest")
	cfg := &config.Config{Fleet: fleetPath}
	var asked []string
	opts := Options{Home: home, GOOS: "darwin", LookPath: alwaysFailLookPath, Exists: alwaysFalseExists,
		AnonymousPull: pullAs(registryauth.PullDenied, &asked)}

	results := RunDoctor(context.Background(), NewFakeRunner(), opts, cfg)
	r := findResult(t, results, "registry-login")
	if r.OK || !r.Person {
		t.Errorf("expected registry-login to fail as a person-only fix, got %+v", r)
	}
	if len(asked) != 1 || asked[0] != "ghcr.io/gm2211/grove-macos-worker:latest" {
		t.Errorf("probed %v", asked)
	}
	if len(r.Items) != 1 || r.Items[0] != asked[0] || !strings.Contains(r.Detail, asked[0]) {
		t.Errorf("the failure must name the image: %+v", r)
	}
	if !strings.Contains(r.Remediation, "Change visibility") || !strings.Contains(r.Remediation, "grove registry pull enable") {
		t.Errorf("Remediation = %q, want the public-visibility and control-plane login options", r.Remediation)
	}
}

// TestRunDoctor_RegistryLoginPassesForPublicImages: an image ghcr.io serves to anyone needs no
// login, so there is nothing to fix (this is what made doctor --fix loop: it failed anyway).
func TestRunDoctor_RegistryLoginPassesForPublicImages(t *testing.T) {
	home := t.TempDir()
	fleetPath := writeFleetYAML(t, home, "ghcr.io/cirruslabs/macos-sequoia-base:latest")
	opts := Options{Home: home, GOOS: "darwin", LookPath: alwaysFailLookPath, Exists: alwaysFalseExists,
		AnonymousPull: pullAs(registryauth.PullPublic, nil)}
	r := findResult(t, RunDoctor(context.Background(), NewFakeRunner(), opts, &config.Config{Fleet: fleetPath}), "registry-login")
	if !r.OK || r.Warn || !strings.Contains(r.Detail, "public") {
		t.Errorf("a public image needs no login, got %+v", r)
	}
}

// TestRunDoctor_RegistryLoginMissingTagAndUnreachable: a missing tag fails (person-only), and a
// registry doctor couldn't ask only warns: never a failure doctor can't stand behind.
func TestRunDoctor_RegistryLoginMissingTagAndUnreachable(t *testing.T) {
	home := t.TempDir()
	fleetPath := writeFleetYAML(t, home, "ghcr.io/acme/base:nope")
	cfg := &config.Config{Fleet: fleetPath}
	opts := Options{Home: home, GOOS: "darwin", LookPath: alwaysFailLookPath, Exists: alwaysFalseExists,
		AnonymousPull: pullAs(registryauth.PullMissing, nil)}
	if r := findResult(t, RunDoctor(context.Background(), NewFakeRunner(), opts, cfg), "registry-login"); r.OK || !r.Person || !strings.Contains(r.Detail, "tag") {
		t.Errorf("missing tag: %+v", r)
	}
	opts.AnonymousPull = pullAs(registryauth.PullUnknown, nil)
	if r := findResult(t, RunDoctor(context.Background(), NewFakeRunner(), opts, cfg), "registry-login"); !r.OK || !r.Warn {
		t.Errorf("unreachable registry: %+v", r)
	}
}

// TestRunDoctor_RegistryLoginOKWhenMarkerPresent covers the healthy path: once
// registryLoginStep's Apply has written the marker (i.e. `grove install --role worker
// --registry-token …` succeeded), doctor reports registry-login as OK.
func TestRunDoctor_RegistryLoginOKWhenMarkerPresent(t *testing.T) {
	home := t.TempDir()
	fleetPath := writeFleetYAML(t, home, "ghcr.io/gm2211/grove-macos-worker:latest")
	cfg := &config.Config{Fleet: fleetPath}
	opts := Options{Home: home, GOOS: "darwin", LookPath: alwaysFailLookPath, Exists: alwaysFalseExists}

	markerDir := filepath.Join(home, ".config", "grove")
	if err := os.MkdirAll(markerDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.WriteFile(filepath.Join(markerDir, "registry-login.ghcr.io"), []byte("gm2211 ghcr.io\n"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	results := RunDoctor(context.Background(), NewFakeRunner(), opts, cfg)
	r := findResult(t, results, "registry-login")
	if !r.OK {
		t.Errorf("expected registry-login to pass once the marker is recorded, got %+v", r)
	}
}

// TestRunDoctor_SkipsRegistryLoginCheckForNonGHCRImages makes sure a fleet.yaml that doesn't
// reference ghcr.io at all (e.g. a self-hosted registry, or images built locally) doesn't get a
// registry-login warning — grove only knows ghcr.io to be private-by-default.
func TestRunDoctor_SkipsRegistryLoginCheckForNonGHCRImages(t *testing.T) {
	home := t.TempDir()
	fleetPath := writeFleetYAML(t, home, "my-registry.example.com/grove-macos-worker:latest")
	cfg := &config.Config{Fleet: fleetPath}
	opts := Options{Home: home, GOOS: "darwin", LookPath: alwaysFailLookPath, Exists: alwaysFalseExists}

	results := RunDoctor(context.Background(), NewFakeRunner(), opts, cfg)
	for _, r := range results {
		if r.Name == "registry-login" {
			t.Errorf("did not expect a registry-login check for a non-ghcr.io image, got %+v", r)
		}
	}
}

func TestCountRunningMacOSVMs(t *testing.T) {
	n, err := countRunningMacOSVMs(`[
		{"Source":"local","Name":"macos-worker1-0","Running":true,"State":"running"},
		{"Source":"local","Name":"macos-worker1-1","Running":false,"State":"stopped"},
		{"Source":"local","Name":"linux-worker1-0","Running":true,"State":"running"}
	]`)
	if err != nil {
		t.Fatalf("countRunningMacOSVMs: %v", err)
	}
	if n != 1 {
		t.Errorf("countRunningMacOSVMs = %d, want 1", n)
	}
}

func TestCheckSandboxHost(t *testing.T) {
	fleetPath := filepath.Join(t.TempDir(), "fleet.yaml")
	writeFleet := func(network string) {
		t.Helper()
		spec := "pools:\n  - name: linux\n    image: img\n    perWorker: 1\n    network: " + network + "\n"
		if err := os.WriteFile(fleetPath, []byte(spec), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	controlPlane := fakeNomadNode{ID: "cp", Name: "cp-1", Status: "ready", Meta: map[string]string{"grove_sandbox_host": "true"}}
	worker := fakeNomadNode{ID: "w", Name: "linux-mac1-0", Status: "ready", Meta: map[string]string{"pool": "linux"}}

	writeFleet("shared")
	cfg := &config.Config{Fleet: fleetPath, Nomad: config.Endpoint{URL: newFakeNomadServer(t, []fakeNomadNode{worker}).URL}}
	if r := checkSandboxHost(context.Background(), cfg); !r.OK || r.Detail != "no sealed pools" {
		t.Errorf("no sealed pools: %+v", r)
	}

	writeFleet("isolated")
	if r := checkSandboxHost(context.Background(), cfg); r.OK || !strings.Contains(r.Detail, "jobs for linux stay pending") || r.Remediation == "" {
		t.Errorf("sealed pool, no sandbox host: %+v", r)
	}

	cfg.Nomad.URL = newFakeNomadServer(t, []fakeNomadNode{worker, controlPlane}).URL
	if r := checkSandboxHost(context.Background(), cfg); !r.OK || !strings.Contains(r.Detail, "cp-1 runs sealed pools' jobs (linux)") {
		t.Errorf("sealed pool with the sandbox host: %+v", r)
	}
}

func TestCheckNomadTLS(t *testing.T) {
	now := time.Now()
	dir := t.TempDir()
	files, _, err := pki.EnsureNomad(dir, pki.ServerSANs{}, now)
	if err != nil {
		t.Fatal(err)
	}
	ep := config.Endpoint{URL: "https://cp:4646", CACert: files.CA, ClientCert: files.CLI, ClientKey: files.CLIKey, NodeCert: files.Node, NodeKey: files.NodeKey}

	if res := checkNomadTLS(ep, now); !res.OK {
		t.Errorf("fresh certificates: %+v", res)
	}
	if res := checkNomadTLS(config.Endpoint{URL: "http://cp:4646"}, now); res.OK {
		t.Error("plain-HTTP Nomad must fail the check")
	}
	expiry, _ := pki.Expiry(files.Node)
	if res := checkNomadTLS(ep, expiry.Add(-pki.RenewBefore+time.Hour)); res.OK || !strings.Contains(res.Detail, "expires") {
		t.Errorf("expiring node certificate: %+v", res)
	}
	if res := checkNomadTLS(config.Endpoint{}, now); !res.OK {
		t.Error("no Nomad configured is not a failure")
	}
}

func TestCheckLocalSocket(t *testing.T) {
	dir, err := os.MkdirTemp("", "gs")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "api.sock")
	if c := checkLocalSocket(path, nil); c.OK {
		t.Fatalf("no users: %+v", c)
	}
	if c := checkLocalSocket(path, []string{"giulio"}); c.OK {
		t.Fatalf("no socket: %+v", c)
	}
	l, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	if c := checkLocalSocket(path, []string{"giulio"}); !c.OK || !strings.Contains(c.Detail, "giulio") {
		t.Fatalf("listening: %+v", c)
	}
}

type fakeTokenNomad struct {
	nomad.Client
	err error
}

func (f fakeTokenNomad) ListNodeTokens(context.Context) ([]nomad.NodeToken, error) { return nil, f.err }

func TestNomadTokenResult(t *testing.T) {
	ctx := context.Background()
	denied := fakeTokenNomad{err: fmt.Errorf("nomad: list ACL tokens: %w", nomad.ErrPermissionDenied)}
	r := nomadTokenResult(ctx, denied)
	if r.OK || !strings.Contains(r.Remediation, "set a management token with `grove config set nomad.token -`") || !strings.Contains(r.Detail, "permission denied") {
		t.Errorf("denied: %+v", r)
	}
	if r := nomadTokenResult(ctx, fakeTokenNomad{}); !r.OK {
		t.Errorf("management token: %+v", r)
	}
	if r := nomadTokenResult(ctx, fakeTokenNomad{err: errors.New("connection refused")}); !r.OK {
		t.Errorf("unreachable nomad is checkNomad's finding, not this one's: %+v", r)
	}
}

type fakeVMLister struct {
	orchard.Client
	vms []orchard.VM
}

func (f fakeVMLister) ListVMs(context.Context) ([]orchard.VM, error) { return f.vms, nil }

func TestBootLoopsResult(t *testing.T) {
	ctx := context.Background()
	if r := bootLoopsResult(ctx, fakeVMLister{vms: []orchard.VM{{Name: "linux-a-0", Worker: "a"}}}); !r.OK {
		t.Errorf("healthy: %+v", r)
	}
	r := bootLoopsResult(ctx, fakeVMLister{vms: []orchard.VM{
		{Name: "linux-a-0", Worker: "a", RestartCount: 9, StartedAt: time.Date(2026, 11, 1, 1, 2, 3, 0, time.UTC)},
		{Name: "linux-a-1", Worker: "a", RestartCount: 5},
	}})
	if r.OK || !strings.Contains(r.Detail, "worker a: 2 VM(s) boot-looping (up to 9 restarts, last started 2026-11-01T01:02:03Z)") {
		t.Errorf("boot loop: %+v", r)
	}
}

// A worker joined through `grove setup` (or a client) has only server.url: it never talks to Orchard
// or Nomad itself, so their missing endpoints are not failures. On the control plane they are.
func TestRunDoctor_OrchardAndNomadOnlyRequiredOnTheControlPlane(t *testing.T) {
	opts := Options{Home: t.TempDir(), GOOS: "darwin", LookPath: alwaysFailLookPath, Exists: alwaysFalseExists}
	worker := &config.Config{Server: config.ServerConfig{URL: "http://127.0.0.1:1"}}
	controlPlane := &config.Config{Server: config.ServerConfig{URL: "http://127.0.0.1:1", Listen: "127.0.0.1:6130"}}
	for _, name := range []string{"orchard-controller", "nomad"} {
		if r := findResult(t, RunDoctor(context.Background(), NewFakeRunner(), opts, worker), name); !r.OK || !strings.Contains(r.Detail, "not used here") {
			t.Errorf("worker: %s should pass as not used here, got %+v", name, r)
		}
		if r := findResult(t, RunDoctor(context.Background(), NewFakeRunner(), opts, controlPlane), name); r.OK || r.Detail != "not configured" {
			t.Errorf("control plane: %s must fail as not configured, got %+v", name, r)
		}
	}
}

func TestBootLoopsResult_LoginSessionFailureWarns(t *testing.T) {
	r := bootLoopsResult(context.Background(), fakeVMLister{vms: []orchard.VM{
		{Name: "macos-a-0", Worker: "a", Status: "failed", StatusMessage: "Failed to get current host key"},
	}})
	if !r.OK || !r.Warn || !strings.Contains(r.Detail, "the worker user on a has no login session") {
		t.Errorf("login-session failure: %+v", r)
	}
}

type joinedOrchard struct {
	orchard.Client
	workers []orchard.Worker
	vms     []orchard.VM
}

func (j joinedOrchard) ListWorkers(context.Context) ([]orchard.Worker, error) { return j.workers, nil }
func (j joinedOrchard) ListVMs(context.Context) ([]orchard.VM, error)         { return j.vms, nil }

type joinedNomad struct {
	nomad.Client
	nodes []nomad.Node
}

func (j joinedNomad) ListNodes(context.Context) ([]nomad.Node, error) { return j.nodes, nil }

func TestVMsJoinedResult(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	started := now.Add(-39 * time.Hour)
	oc := joinedOrchard{
		workers: []orchard.Worker{{Name: "a"}, {Name: "b", Offline: true}, {Name: "c"}},
		vms: []orchard.VM{
			{Name: "linux-a-0", Worker: "a", Status: "running", StartedAt: started},
			{Name: "linux-b-0", Worker: "b", Status: "running", StartedAt: started},
			{Name: "linux-c-0", Worker: "c", Status: "running", StartedAt: started},
		},
	}
	// Orchard and Nomad alone: the grove version is unknown.
	r := vmsJoinedResult(ctx, oc, joinedNomad{nodes: []nomad.Node{{Name: "linux-c-0", Status: "ready"}}}, nil, now)
	if r.OK || !r.Person || !strings.Contains(r.Detail, "a: 1 running VM (linux-a-0) with no ready Nomad node for 39h; grove version unknown here") ||
		strings.Contains(r.Detail, "linux-b-0") || strings.Contains(r.Detail, "linux-c-0") ||
		!strings.Contains(r.Remediation, "brew upgrade gm2211/grove/grove && grove install --role worker") || !strings.Contains(r.Remediation, "grove doctor --fix") {
		t.Errorf("fallback: %+v", r)
	}
	// Everyone joined.
	if r := vmsJoinedResult(ctx, oc, joinedNomad{nodes: []nomad.Node{{Name: "linux-a-0", Status: "ready"}, {Name: "linux-b-0", Status: "ready"}, {Name: "linux-c-0", Status: "ready"}}}, nil, now); !r.OK {
		t.Errorf("joined: %+v", r)
	}
	// The grove API knows the version and the Nomad error.
	api := func(context.Context) (*fleetView, error) {
		v := &fleetView{Problems: []fleet.Problem{{Kind: fleet.ProblemNotJoined, VM: "linux-a-0", Worker: "a", Since: started,
			Reason: "dial tcp 100.101.229.60:4647: i/o timeout", Fix: fleet.NotJoinedFix("")}}}
		v.Workers = append(v.Workers, struct {
			Name   string `json:"name"`
			Online bool   `json:"online"`
		}{"a", true})
		return v, nil
	}
	r = vmsJoinedResult(ctx, oc, joinedNomad{}, api, now)
	if r.OK || !strings.Contains(r.Detail, "grove too old to report its version") || !strings.Contains(r.Detail, "last Nomad error: dial tcp 100.101.229.60:4647: i/o timeout") ||
		strings.Contains(r.Remediation, "or grove doctor --fix") {
		t.Errorf("api: %+v", r)
	}
}

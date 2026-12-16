package gpunode

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"

	"github.com/gm2211/grove/internal/compute"
	"github.com/gm2211/grove/internal/fleet"
	"github.com/gm2211/grove/internal/pki"
	"github.com/gm2211/grove/internal/server"
)

func TestParseNvidiaSMI(t *testing.T) {
	g, err := ParseNvidiaSMI("NVIDIA GeForce RTX 5080, 16303, 12.0\n")
	if err != nil {
		t.Fatal(err)
	}
	want := compute.GPU{Backend: compute.BackendCUDA, Vendor: "nvidia", Model: "nvidia-geforce-rtx-5080", MemoryMiB: 16303, ComputeCapability: "12.0", Count: 1}
	if len(g) != 1 || g[0] != want {
		t.Fatalf("got %+v, want %+v", g, want)
	}
	// g-windows: each kind of card keeps its own memory, and cards of one kind are counted.
	g, err = ParseNvidiaSMI("NVIDIA GeForce RTX 3070, 8192, 8.6\nNVIDIA GeForce RTX 5080, 16303, 12.0\nNVIDIA GeForce RTX 3070, 8192, 8.6\n")
	small := compute.GPU{Backend: compute.BackendCUDA, Vendor: "nvidia", Model: "nvidia-geforce-rtx-3070", MemoryMiB: 8192, ComputeCapability: "8.6", Count: 2}
	if err != nil || len(g) != 2 || g[0] != want || g[1] != small {
		t.Fatalf("mixed GPUs: %+v %v", g, err)
	}
	for _, bad := range []string{"", "x", "NVIDIA, lots, 1"} {
		if _, err := ParseNvidiaSMI(bad); err == nil {
			t.Errorf("%q parsed", bad)
		}
	}
}

type fakeRunner struct{ calls []string }

func (f *fakeRunner) Run(_ context.Context, name string, args ...string) (string, string, error) {
	f.calls = append(f.calls, strings.Join(append([]string{name}, args...), " "))
	if strings.HasSuffix(name, "nvidia-smi") {
		return "NVIDIA GeForce RTX 5080, 16303, 12.0\n", "", nil
	}
	return "", "", nil
}

func identity(t *testing.T, name string, now time.Time) (*fleet.NodeIdentity, *pki.CA) {
	t.Helper()
	files, _, err := pki.EnsureNomad(filepath.Join(t.TempDir(), "tls"), pki.ServerSANs{}, now)
	if err != nil {
		t.Fatal(err)
	}
	ca, err := pki.LoadCA(files.CA, files.CAKey)
	if err != nil {
		t.Fatal(err)
	}
	caPEM, _ := os.ReadFile(files.CA)
	cert, err := ca.IssueNode(name, now, pki.NodeCertValidity)
	if err != nil {
		t.Fatal(err)
	}
	return &fleet.NodeIdentity{Name: name, NodePool: "cuda", CA: string(caPEM), Cert: cert.Cert, Key: cert.Key, NotAfter: cert.NotAfter, IntroToken: "eyJ.intro.tok", Servers: []string{"100.64.0.1:4647"}}, ca
}

func TestValidateRefusesWhatANodeMustNotWrite(t *testing.T) {
	now := time.Now()
	id, _ := identity(t, "g-windows", now)
	if err := Validate(id, now); err != nil {
		t.Fatalf("good identity refused: %v", err)
	}
	other, _ := identity(t, "g-windows", now)
	cases := map[string]func(n *fleet.NodeIdentity){
		"name":       func(n *fleet.NodeIdentity) { n.Name = "a\"; x = 1" },
		"pool":       func(n *fleet.NodeIdentity) { n.NodePool = "../x" },
		"no server":  func(n *fleet.NodeIdentity) { n.Servers = nil },
		"hostname":   func(n *fleet.NodeIdentity) { n.Servers = []string{"evil.example:4647"} },
		"port":       func(n *fleet.NodeIdentity) { n.Servers = []string{"100.64.0.1:22"} },
		"token":      func(n *fleet.NodeIdentity) { n.IntroToken = "a\"\nb" },
		"key":        func(n *fleet.NodeIdentity) { n.Key = other.Key },
		"foreign CA": func(n *fleet.NodeIdentity) { n.CA = other.CA },
	}
	for name, mutate := range cases {
		n := *id
		mutate(&n)
		if err := Validate(&n, now); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestApplyWritesRootOnlyFilesAndConfig(t *testing.T) {
	now := time.Now()
	p := Paths{Root: t.TempDir()}
	id, _ := identity(t, "g-windows", now)
	a, err := Apply(p, id, now)
	if err != nil || !a.Config || !a.Cert || !a.Intro {
		t.Fatalf("first apply: %+v %v", a, err)
	}
	for _, f := range []string{filepath.Join(p.TLSDir(), "node-key.pem"), p.IntroToken(), p.NodeConfig()} {
		fi, err := os.Stat(f)
		if err != nil || fi.Mode().Perm() != 0o600 {
			t.Errorf("%s: %v %v", f, fi, err)
		}
	}
	if fi, _ := os.Stat(p.TLSDir()); fi.Mode().Perm() != 0o700 {
		t.Errorf("tls dir mode %v", fi.Mode())
	}
	cfg, _ := os.ReadFile(p.NodeConfig())
	for _, want := range []string{`name = "g-windows"`, `node_pool = "cuda"`, `"100.64.0.1:4647"`, "verify_https_client    = true", "rpc                    = true"} {
		if !strings.Contains(string(cfg), want) {
			t.Errorf("grove-node.hcl lacks %q:\n%s", want, cfg)
		}
	}
	if strings.Contains(string(cfg), id.IntroToken) || strings.Contains(string(cfg), "PRIVATE KEY") {
		t.Error("grove-node.hcl holds a secret")
	}
	if static, _ := os.ReadFile(p.StaticConfig()); string(static) != RenderStaticConfig(p) {
		t.Errorf("client.hcl not written:\n%s", static)
	}
	if a, err := Apply(p, id, now); err != nil || a.Config || a.Cert || a.Intro {
		t.Fatalf("same identity again: %+v %v", a, err)
	}
	// A client.hcl from an older grove (no advertise block: Nomad would not start) is replaced,
	// and Nomad restarts for it.
	if err := os.WriteFile(p.StaticConfig(), []byte("# older\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if a, err := Apply(p, id, now); err != nil || !a.Config {
		t.Fatalf("stale client.hcl: %+v %v", a, err)
	}
	if fi, _ := os.Stat(p.StaticConfig()); fi.Mode().Perm() != 0o644 {
		t.Errorf("client.hcl mode %v", fi.Mode())
	}
	if !CertNotAfter(p).Equal(id.NotAfter.Truncate(time.Second)) && CertNotAfter(p).Sub(id.NotAfter).Abs() > time.Second {
		t.Errorf("CertNotAfter = %v, want %v", CertNotAfter(p), id.NotAfter)
	}

	// A symlink planted where the key goes is never written through.
	os.Remove(filepath.Join(p.TLSDir(), "node-key.pem"))
	target := filepath.Join(t.TempDir(), "stolen")
	os.Symlink(target, filepath.Join(p.TLSDir(), "node-key.pem"))
	if _, err := Apply(p, id, now); err == nil {
		t.Fatal("wrote through a symlink")
	}
	if _, err := os.Stat(target); err == nil {
		t.Fatal("the symlink's target was created")
	}
}

func parseHCL(t *testing.T, name, src string) {
	t.Helper()
	if _, diags := hclsyntax.ParseConfig([]byte(src), name, hcl.InitialPos); diags.HasErrors() {
		t.Fatalf("%s: %v\n%s", name, diags, src)
	}
}

func TestConfigsParseAndFence(t *testing.T) {
	p := Paths{}
	static := RenderStaticConfig(p)
	parseHCL(t, "client.hcl", static)
	for _, want := range []string{`"driver.allowlist" = "docker"`, "allow_privileged = false", `allow_runtimes   = ["runc", "nvidia"]`, `grove_gpu_node = "true"`, "nomad-device-nvidia", `bind_addr  = "127.0.0.1"`, `rpc  = "127.0.0.1:4647"`} {
		if !strings.Contains(static, want) {
			t.Errorf("client.hcl lacks %q", want)
		}
	}
	if strings.Contains(static, "server {") {
		t.Error("a GPU node must not run a Nomad server")
	}
	now := time.Now()
	id, _ := identity(t, "g-windows", now)
	parseHCL(t, "grove-node.hcl", RenderNodeConfig(p, id))
	if GPUNodeMetaKey != server.GPUNodeMeta {
		t.Fatalf("GPUNodeMetaKey %q != server.GPUNodeMeta %q", GPUNodeMetaKey, server.GPUNodeMeta)
	}
	if CloudNodeMetaKey != server.CloudNodeMeta {
		t.Fatalf("CloudNodeMetaKey %q != server.CloudNodeMeta %q", CloudNodeMetaKey, server.CloudNodeMeta)
	}
}

type fakePoller struct {
	asked []bool
	resp  func(want bool) *server.BrokerEntriesResponse
	gpus  []compute.GPU
}

func (f *fakePoller) GPUNodePoll(_ context.Context, gpus []compute.GPU, _ *server.GroveReport, want bool) (*server.BrokerEntriesResponse, error) {
	f.asked = append(f.asked, want)
	f.gpus = gpus
	return f.resp(want), nil
}

func TestAgentEnrolsThenOnlyRenews(t *testing.T) {
	now := time.Now()
	id, _ := identity(t, "g-windows", now)
	registered := false
	poll := &fakePoller{resp: func(want bool) *server.BrokerEntriesResponse {
		r := &server.BrokerEntriesResponse{GPUNode: &server.GPUNodeStatus{Pool: "cuda", Registered: registered}}
		if want {
			r.NomadNode = id
		}
		return r
	}}
	run := &fakeRunner{}
	clock := now
	a := &Agent{Poll: poll, Run: run, Paths: Paths{Root: t.TempDir()}, Now: func() time.Time { return clock },
		Detect: func(ctx context.Context) ([]compute.GPU, error) { return Detect(ctx, run, nil) }}
	if err := a.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !poll.asked[0] || len(poll.gpus) != 1 || poll.gpus[0].MemoryMiB != 16303 {
		t.Fatalf("first tick: asked %v gpu %+v", poll.asked, poll.gpus)
	}
	if !strings.Contains(strings.Join(run.calls, "\n"), "systemctl restart nomad") {
		t.Fatalf("nomad not restarted: %v", run.calls)
	}
	// Registered now: the next polls don't ask (no new intro tokens) until renewal is due.
	registered = true
	clock = clock.Add(time.Minute)
	a.Tick(context.Background())
	clock = clock.Add(time.Minute)
	a.Tick(context.Background())
	if poll.asked[2] {
		t.Fatalf("a registered node with a fresh certificate asked again: %v", poll.asked)
	}
	clock = now.Add(pki.NodeCertValidity - RenewBefore + time.Minute)
	a.Tick(context.Background())
	if !poll.asked[3] {
		t.Fatalf("renewal not asked: %v", poll.asked)
	}
}

func TestRenderCloudStaticConfig(t *testing.T) {
	c := RenderCloudStaticConfig(Paths{})
	for _, bad := range []string{"nvidia", GPUNodeMetaKey, `node_class = "gpu"`, "gpu-node install"} {
		if strings.Contains(c, bad) {
			t.Errorf("cloud config still has %q:\n%s", bad, c)
		}
	}
	for _, want := range []string{CloudNodeMetaKey + ` = "true"`, `allow_runtimes   = ["runc"]`, `"driver.allowlist" = "docker"`, "allow_privileged = false", "enabled = false", `node_class = "cloud"`} {
		if !strings.Contains(c, want) {
			t.Errorf("cloud config lacks %q:\n%s", want, c)
		}
	}
}

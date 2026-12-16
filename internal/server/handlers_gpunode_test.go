package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gm2211/grove/internal/broker"
	"github.com/gm2211/grove/internal/compute"
	"github.com/gm2211/grove/internal/dispatch"
	"github.com/gm2211/grove/internal/fleet"
)

type fakeGPUEnroller struct {
	pool       string
	registered bool
	asked      []string
}

func (f *fakeGPUEnroller) Pool() string { return f.pool }
func (f *fakeGPUEnroller) Registered(context.Context, string, string) (bool, error) {
	return f.registered, nil
}
func (f *fakeGPUEnroller) Identity(_ context.Context, name string) (*fleet.NodeIdentity, error) {
	f.asked = append(f.asked, name)
	id := &fleet.NodeIdentity{Name: name, NodePool: f.pool, CA: "CA", Cert: "CERT", Key: "KEY", NotAfter: time.Now().Add(24 * time.Hour), Servers: []string{"100.64.0.1:4647"}}
	if !f.registered {
		id.IntroToken = "INTRO"
	}
	return id, nil
}

func gpuPoll(t *testing.T, srv *Server, token, query string, gpu *compute.GPU) BrokerEntriesResponse {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/broker/entries"+query, nil)
	req.Host = "grove.tail1234.ts.net:6120"
	req.RemoteAddr = "127.0.0.1:1"
	req.Header.Set("Authorization", "Bearer "+token)
	if gpu != nil {
		SetGPUReport(req.Header, []compute.GPU{*gpu})
	}
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("poll: %d %s", rec.Code, rec.Body)
	}
	var resp BrokerEntriesResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	return resp
}

// Only an approved GPU node's own bound credential gets a Nomad identity; a worker's never does.
func TestGPUNode_IdentityOnlyForApprovedGPUNodes(t *testing.T) {
	access, err := NewAccessStore(filepath.Join(t.TempDir(), "devices.json"))
	if err != nil {
		t.Fatal(err)
	}
	enroller := &fakeGPUEnroller{pool: "cuda"}
	// A job entry under the GPU node's name must never reach it: it runs no broker.
	fd := &fakeDispatch{jobs: map[string]*dispatch.Job{}, brokerEntries: map[string][]broker.Entry{"g-windows": {{Placeholder: "gph1_x", Kind: "github", Token: "REAL"}}}}
	srv := newTestServer(nil, nil, fd, Options{Token: "operator", AccessStore: access, GPUNodes: enroller})
	nodeTok, _, err := access.IssueJoinedBoundRole("g-windows", []string{ScopeBroker}, Binding{IP: "127.0.0.1"}, RoleGPUNode)
	if err != nil {
		t.Fatal(err)
	}
	workerTok, _, err := access.IssueJoinedBound("mac-1", []string{ScopeBroker}, Binding{IP: "127.0.0.1"})
	if err != nil {
		t.Fatal(err)
	}

	if resp := gpuPoll(t, srv, workerTok, "?nomadNode=1", nil); resp.NomadNode != nil || resp.GPUNode != nil {
		t.Fatalf("a worker's broker credential got GPU node material: %+v", resp)
	}
	rtx := compute.GPU{Backend: compute.BackendCUDA, Model: "NVIDIA GeForce RTX 5080", MemoryMiB: 16303, ComputeCapability: "12.0", Count: 1}
	resp := gpuPoll(t, srv, nodeTok, "", &rtx)
	if len(resp.Entries) != 0 || resp.KeychainUnlock != "" || resp.VMImagePull != nil {
		t.Fatalf("a GPU node got broker material: %+v", resp)
	}
	if resp.NomadNode != nil || resp.GPUNode == nil || resp.GPUNode.Pool != "cuda" || resp.GPUNode.Registered {
		t.Fatalf("plain poll: %+v", resp)
	}
	resp = gpuPoll(t, srv, nodeTok, "?nomadNode=1", &rtx)
	if resp.NomadNode == nil || resp.NomadNode.IntroToken != "INTRO" || resp.NomadNode.Key != "KEY" {
		t.Fatalf("identity: %+v", resp.NomadNode)
	}
	if s := resp.NomadNode.String(); strings.Contains(s, "KEY") || strings.Contains(s, "INTRO") {
		t.Fatalf("String leaks: %s", s)
	}

	nodes := srv.GPUNodes()
	if len(nodes) != 1 || nodes[0].Name != "g-windows" || nodes[0].GPU.Model != "nvidia-geforce-rtx-5080" || nodes[0].GPU.ComputeCapability != "12.0" || !nodes[0].Online || nodes[0].Pool != "cuda" {
		t.Fatalf("GPUNodes %+v", nodes)
	}
	if pool, ok := srv.GPUNodePool("g-windows"); !ok || pool != "cuda" {
		t.Fatalf("GPUNodePool(g-windows) = %q %v", pool, ok)
	}
	if _, ok := srv.GPUNodePool("mac-1"); ok {
		t.Fatal("a worker is a GPU node")
	}
}

func TestParseGPUReport(t *testing.T) {
	h := http.Header{}
	h.Set(GPUReportHeader, `{"backend":"metal","memoryMiB":1}`)
	if _, ok := ParseGPUReport(h); ok {
		t.Error("a GPU node reporting metal was accepted")
	}
	h.Set(GPUReportHeader, `{"backend":"cuda","memoryMiB":16303,"vendor":"evil","unified":true,"computeCapability":"12.0; rm","count":999}`)
	g, ok := ParseGPUReport(h)
	if !ok || len(g) != 1 || g[0].Vendor != "nvidia" || g[0].Unified || g[0].ComputeCapability != "" || g[0].Count != 64 {
		t.Errorf("got %+v %v", g, ok)
	}
	h.Set(GPUReportHeader, strings.Repeat("x", 2000))
	if _, ok := ParseGPUReport(h); ok {
		t.Error("oversized report accepted")
	}
}

func TestJoin_GPUNodeRequestIsBrokerOnlyAndRecorded(t *testing.T) {
	access, err := NewAccessStore(filepath.Join(t.TempDir(), "devices.json"))
	if err != nil {
		t.Fatal(err)
	}
	srv := newTestServer(nil, nil, nil, Options{Token: "operator", AccessStore: access})
	rec := peerRequest(srv, http.MethodPost, "/api/v1/join/requests", `{"name":"g-windows","tailnetIp":"127.0.0.1","gpuNode":true}`, "127.0.0.1:1", "")
	if rec.Code != http.StatusCreated || !strings.Contains(rec.Body.String(), `"gpuNode":true`) {
		t.Fatalf("create: %d %s", rec.Code, rec.Body)
	}
	var created struct{ Code string }
	_ = json.Unmarshal(rec.Body.Bytes(), &created)
	if rec := peerRequest(srv, http.MethodGet, "/api/v1/join/pending", "", "127.0.0.1:1", "operator"); !strings.Contains(rec.Body.String(), `"gpuNode":true`) {
		t.Fatalf("pending: %s", rec.Body)
	}
	if rec := peerRequest(srv, http.MethodPost, "/api/v1/join/approve/"+created.Code, "", "127.0.0.1:1", "operator"); rec.Code != http.StatusOK {
		t.Fatalf("approve: %d %s", rec.Code, rec.Body)
	}
	if !access.GPUNodeNames()["g-windows"] {
		t.Fatal("approved GPU node has no RoleGPUNode credential")
	}
}

// Each kind of card is offered with its own memory, while the report's top level still says what a
// control plane from before Cards reads: the smallest card and how many there are.
func TestGPUReport_MixedCards(t *testing.T) {
	big := compute.GPU{Backend: compute.BackendCUDA, Vendor: "nvidia", Model: "nvidia-geforce-rtx-5080", MemoryMiB: 16303, ComputeCapability: "12.0", Count: 1}
	small := compute.GPU{Backend: compute.BackendCUDA, Vendor: "nvidia", Model: "nvidia-geforce-rtx-3070", MemoryMiB: 8192, ComputeCapability: "8.6", Count: 1}
	h := http.Header{}
	SetGPUReport(h, []compute.GPU{big, small})
	got, ok := ParseGPUReport(h)
	if !ok || len(got) != 2 || got[0] != big || got[1] != small {
		t.Fatalf("got %+v %v", got, ok)
	}
	var legacy compute.GPU
	if err := json.Unmarshal([]byte(h.Get(GPUReportHeader)), &legacy); err != nil || legacy.MemoryMiB != 8192 || legacy.Count != 2 {
		t.Fatalf("legacy view %+v %v", legacy, err)
	}
	// An older node sends no cards.
	h.Set(GPUReportHeader, `{"backend":"cuda","model":"nvidia-geforce-rtx-3070","memoryMiB":8192,"count":2}`)
	if got, ok := ParseGPUReport(h); !ok || len(got) != 1 || got[0].Count != 2 {
		t.Fatalf("older node: %+v %v", got, ok)
	}
	// Too many kinds for the header: the summary still goes out.
	var many []compute.GPU
	for i := range 20 {
		g := big
		g.MemoryMiB += i
		many = append(many, g)
	}
	SetGPUReport(h, many)
	if got, ok := ParseGPUReport(h); !ok || len(got) != 1 || got[0].Count != 20 {
		t.Fatalf("many kinds: %+v %v", got, ok)
	}
}

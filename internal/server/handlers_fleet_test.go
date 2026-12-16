package server

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gm2211/grove/internal/dispatch"
	"github.com/gm2211/grove/internal/fleet"
	"github.com/gm2211/grove/internal/nomad"
	"github.com/gm2211/grove/internal/orchard"
)

func TestHandleFleet_Normalizes(t *testing.T) {
	oc := &fakeOrchard{
		workers: []orchard.Worker{
			{
				Name:             "mac1",
				Arch:             "arm64",
				Offline:          false,
				SchedulingPaused: false,
				Resources:        map[string]uint64{"logical-cores": 8, "memory-mib": 16384, "org.cirruslabs.tart-vms": 2},
				Labels:           map[string]string{"role": "worker"},
			},
		},
		vms: []orchard.VM{
			{Name: "linux-mac1-0", Worker: "mac1", Status: "running", CPU: 4, Memory: 8192, Labels: map[string]string{"org.cirruslabs.orchard.worker-name": "mac1"}},
		},
	}
	nc := &fakeNomad{
		nodes: []nomad.Node{
			{ID: "node-1", Name: "linux-mac1-0", Status: "ready", Meta: map[string]string{"pool": "linux", "vm": "linux-mac1-0", "host": "mac1"}, MemoryMiB: 8192, RunningAllocs: 1},
		},
	}
	srv := newTestServer(oc, nc, nil, Options{})

	req := httptest.NewRequest(http.MethodGet, "/api/v1/fleet", nil)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}

	var resp FleetResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}

	if len(resp.Workers) != 1 || resp.Workers[0].Name != "mac1" || resp.Workers[0].Kind != "worker" {
		t.Fatalf("workers = %+v", resp.Workers)
	}
	if c := resp.Workers[0].Capacity; c.CPU != 8 || c.MemoryMiB != 16384 || c.VMSlots != 2 {
		t.Errorf("worker capacity = %+v", c)
	}
	if resp.Workers[0].Running != 1 {
		t.Errorf("worker running = %d, want 1 (one running vm on mac1)", resp.Workers[0].Running)
	}
	if !resp.Workers[0].Online {
		t.Errorf("worker online = false, want true")
	}

	if len(resp.VMs) != 1 || resp.VMs[0].Kind != "vm" || !resp.VMs[0].Online {
		t.Fatalf("vms = %+v", resp.VMs)
	}
	if resp.VMs[0].Host != "mac1" {
		t.Errorf("vm host = %q, want mac1", resp.VMs[0].Host)
	}
	if resp.VMs[0].Pool != "linux" {
		t.Errorf("vm pool = %q, want linux (derived from the VM name, not a label)", resp.VMs[0].Pool)
	}

	if len(resp.Nodes) != 1 || resp.Nodes[0].Kind != "node" || !resp.Nodes[0].Online {
		t.Fatalf("nodes = %+v", resp.Nodes)
	}
	if resp.Nodes[0].Running != 1 {
		t.Errorf("node running = %d, want 1", resp.Nodes[0].Running)
	}
}

func TestHandleFleet_Totals(t *testing.T) {
	oc := &fakeOrchard{
		workers: []orchard.Worker{
			{Name: "mac1", Offline: false, SchedulingPaused: false},
			{Name: "mac2", Offline: true, SchedulingPaused: false},
			{Name: "mac3", Offline: false, SchedulingPaused: true},
		},
		vms: []orchard.VM{
			{Name: "linux-mac1-0", Worker: "mac1", Status: "running"},
			{Name: "linux-mac1-1", Worker: "mac1", Status: "stopped"},
		},
	}
	nc := &fakeNomad{
		nodes: []nomad.Node{
			{ID: "node-1", Name: "n1", Status: "ready", Drain: false},
			{ID: "node-2", Name: "n2", Status: "ready", Drain: true},
			{ID: "node-3", Name: "n3", Status: "down", Drain: false},
		},
	}
	ds := &fakeDispatch{jobs: map[string]*dispatch.Job{
		"j1": {ID: "j1", Status: dispatch.StatusRunning},
		"j2": {ID: "j2", Status: dispatch.StatusRunning},
		"j3": {ID: "j3", Status: dispatch.StatusPending},
		"j4": {ID: "j4", Status: dispatch.StatusSuccess},
	}}
	srv := newTestServer(oc, nc, ds, Options{})

	before := time.Now().UTC()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/fleet", nil)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	after := time.Now().UTC()
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}

	var resp FleetResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}

	if resp.FetchedAt.IsZero() || resp.FetchedAt.Before(before) || resp.FetchedAt.After(after) {
		t.Errorf("FetchedAt = %v, want between %v and %v", resp.FetchedAt, before, after)
	}

	want := FleetTotals{
		WorkersOnline:   2,
		WorkersCordoned: 1,
		VMsRunning:      1,
		NodesReady:      2,
		NodesDraining:   1,
		JobsRunning:     2,
		JobsPending:     1,
	}
	if resp.Totals != want {
		t.Errorf("Totals = %+v, want %+v", resp.Totals, want)
	}
}

func TestHandleFleet_UpstreamErrorBecomesBadGateway(t *testing.T) {
	oc := &fakeOrchard{listErr: errors.New("boom")}
	srv := newTestServer(oc, nil, nil, Options{})
	req := httptest.NewRequest(http.MethodGet, "/api/v1/fleet", nil)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502", rec.Code)
	}
}

// GET /fleet is read scope; a VM's startup script carries the isolated-network Tailscale auth key
// and pool setup commands, so it (and the shutdown script) must never appear in the response.
func TestHandleFleet_StripsVMScripts(t *testing.T) {
	oc := &fakeOrchard{vms: []orchard.VM{{
		Name: "linux-mac1-0", Worker: "mac1", Status: "running",
		StartupScript:  "tailscale up --auth-key=tskey-client-SECRET",
		ShutdownScript: "echo shutdown-SECRET",
	}}}
	srv := newTestServer(oc, nil, nil, Options{})
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/fleet", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, leak := range []string{"SECRET", "startupScript", "shutdownScript"} {
		if strings.Contains(body, leak) {
			t.Errorf("GET /fleet leaked %q: %s", leak, body)
		}
	}
	if len(oc.vms[0].StartupScript) == 0 {
		t.Error("handler mutated the orchard VM it was handed")
	}
}

func TestHandleFleet_NotJoinedCarriesGroveFixAndReason(t *testing.T) {
	started := time.Now().Add(-39 * time.Hour)
	oc := &fakeOrchard{
		workers: []orchard.Worker{{Name: "old-mac"}, {Name: "new-mac"}, {Name: "off-mac", Offline: true}},
		vms: []orchard.VM{
			{Name: "linux-old-mac-0", Worker: "old-mac", Status: "running", StartedAt: started},
			{Name: "linux-new-mac-0", Worker: "new-mac", Status: "running", StartedAt: started},
			{Name: "linux-off-mac-0", Worker: "off-mac", Status: "running", StartedAt: started},
		},
	}
	srv := newTestServer(oc, &fakeNomad{}, nil, Options{})
	srv.fleetReconcile.SetNotJoinedReasons(map[string]string{"linux-old-mac-0": "dial tcp 100.101.229.60:4647: i/o timeout"})
	srv.workerGroves.observe("new-mac", GroveReport{Version: "0.1.91"})

	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/fleet", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}
	var resp FleetResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	byVM := map[string]fleet.Problem{}
	for _, p := range resp.Problems {
		byVM[p.VM] = p
	}
	old := byVM["linux-old-mac-0"]
	if old.Kind != fleet.ProblemNotJoined || old.Grove != "" || old.Fix != "brew upgrade gm2211/grove/grove && grove install --role worker" ||
		old.Reason != "dial tcp 100.101.229.60:4647: i/o timeout" || !strings.Contains(old.Detail, old.Reason) {
		t.Errorf("old worker: %+v", old)
	}
	cur := byVM["linux-new-mac-0"]
	if cur.Grove != "0.1.91" || cur.Fix != "grove doctor --fix" || cur.Reason != "" {
		t.Errorf("current worker: %+v", cur)
	}
	if off := byVM["linux-off-mac-0"]; off.Fix != "" || off.Grove != "" {
		t.Errorf("offline worker must carry no fix: %+v", off)
	}
}

// A Mac grove keeps off its pools because it can't get their images has no VM to speak for it: it
// must still be listed, and must not offer slots nothing can fill.
func TestHandleFleet_AWorkerHeldForItsImageIsAProblemWithNoSlots(t *testing.T) {
	slots := map[string]uint64{"org.cirruslabs.tart-vms": 2}
	oc := &fakeOrchard{workers: []orchard.Worker{{Name: "studio", Resources: slots}, {Name: "mbp", Resources: slots}}}
	srv := newTestServer(oc, &fakeNomad{}, nil, Options{})
	srv.FleetReconcile().Report(fleet.Plan{ImageMissing: []fleet.ImageMissing{
		{Pool: "linux", Worker: "studio", Image: "ghcr.io/x/linux@sha256:2", Reason: "failed to clone the VM"},
	}}, nil, time.Now())

	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/fleet", nil))
	var resp FleetResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("status %d: %v", rec.Code, err)
	}
	if len(resp.Problems) != 1 || resp.Problems[0].Kind != fleet.ProblemImageUnavailable || resp.Problems[0].Worker != "studio" {
		t.Errorf("problems = %+v, want the studio's missing image", resp.Problems)
	}
	got := map[string]int{}
	for _, w := range resp.Workers {
		got[w.Name] = w.Capacity.VMSlots
	}
	if got["studio"] != 0 || got["mbp"] != 2 {
		t.Errorf("slots = %v, want studio 0 and mbp 2", got)
	}
}

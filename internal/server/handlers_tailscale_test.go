package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gm2211/grove/internal/dispatch"
	"github.com/gm2211/grove/internal/orchard"
)

type fakeTailscale struct {
	rep       TailscaleReport
	requested int
}

func (f *fakeTailscale) Report() TailscaleReport { return f.rep }
func (f *fakeTailscale) Request()                { f.requested++ }

func brokerSyncTailscale(srv *Server, token string, ts TailscaleReport) BrokerEntriesResponse {
	req := httptest.NewRequest(http.MethodGet, "/api/v1/broker/entries", nil)
	req.Host = "grove.tail1234.ts.net:6120"
	req.RemoteAddr = "127.0.0.1:1"
	req.Header.Set("Authorization", "Bearer "+token)
	GroveReport{Version: "0.1.88", UpdateMode: UpdateModeAuto}.SetHeaders(req.Header)
	ts.SetHeaders(req.Header)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	var got BrokerEntriesResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &got)
	return got
}

// The round trip: a worker reports its Mac's Tailscale on its broker sync, an operator asks for an
// update, only that worker's broker is told, and the request settles once the worker reports the
// finished update.
func TestTailscaleUpdate_RequestReachesOnlyThatWorkerAndSettles(t *testing.T) {
	access, err := NewAccessStore(filepath.Join(t.TempDir(), "devices.json"))
	if err != nil {
		t.Fatal(err)
	}
	oc := &fakeOrchard{workers: []orchard.Worker{{Name: "mac-1"}, {Name: "studio"}}}
	cp := &fakeTailscale{rep: TailscaleReport{Variant: "standalone", Version: "1.106.4", Latest: "1.106.5", Node: "g-macbook-m5.tail1234.ts.net"}}
	srv := newTestServer(oc, nil, &fakeDispatch{jobs: map[string]*dispatch.Job{}}, Options{Token: "operator", AccessStore: access, TailscaleUpdate: cp})
	clock := time.Date(2026, 12, 12, 21, 0, 0, 0, time.UTC)
	srv.workerTailscales.now = func() time.Time { return clock }
	mac1, _, _ := access.IssueJoinedBound("mac-1", []string{ScopeBroker}, Binding{IP: "127.0.0.1"})
	studio, _, _ := access.IssueJoinedBound("studio", []string{ScopeBroker}, Binding{IP: "127.0.0.1"})
	reader, _, _ := access.Issue("viewer", []string{ScopeRead})

	mac1Old := TailscaleReport{Variant: "standalone", Version: "1.106.4", Latest: "1.106.5", Node: "g-macbook-m5.tail1234.ts.net", BackendState: "Running"}
	studioOld := TailscaleReport{Variant: "homebrew", Version: "1.106.4", Latest: "1.106.5", Node: "studio.tail1234.ts.net", BackendState: "Running"}
	if got := brokerSyncTailscale(srv, mac1, mac1Old); got.UpdateTailscale {
		t.Fatal("asked to update with no request")
	}
	brokerSyncTailscale(srv, studio, studioOld)
	w, fr := fleetWorker(t, srv, "mac-1")
	if w.Tailscale == nil || w.Tailscale.Version != "1.106.4" || !w.Tailscale.UpdateAvailable || w.Tailscale.Variant != "standalone" {
		t.Fatalf("fleet tailscale = %+v", w.Tailscale)
	}
	// The control plane is on mac-1's Mac (the same node), so its line says whose update covers it.
	if fr.ControlPlaneTailscale == nil || fr.ControlPlaneTailscale.SameMachineAs != "mac-1" || !fr.ControlPlaneTailscale.UpdateAvailable {
		t.Fatalf("control plane tailscale = %+v", fr.ControlPlaneTailscale)
	}

	// Only an operator may ask.
	for _, tok := range []string{reader, mac1} {
		for _, path := range []string{"/api/v1/workers/mac-1/tailscale/update", "/api/v1/fleet/tailscale/update"} {
			if rec := peerRequest(srv, http.MethodPost, path, "", "127.0.0.1:1", tok); rec.Code != http.StatusForbidden {
				t.Fatalf("non-operator POST %s: %d", path, rec.Code)
			}
		}
	}
	rec := peerRequest(srv, http.MethodPost, "/api/v1/workers/studio/tailscale/update", "", "127.0.0.1:1", "operator")
	if rec.Code != http.StatusAccepted || !strings.Contains(rec.Body.String(), `"requested":true`) {
		t.Fatalf("update: %d %s", rec.Code, rec.Body)
	}
	clock = clock.Add(10 * time.Second)
	if got := brokerSyncTailscale(srv, mac1, mac1Old); got.UpdateTailscale {
		t.Fatal("another worker was told to update Tailscale")
	}
	if got := brokerSyncTailscale(srv, studio, studioOld); !got.UpdateTailscale || got.UpdateGrove {
		t.Fatalf("the worker was not told (or told to update grove too): %+v", got)
	}
	if w, _ := fleetWorker(t, srv, "studio"); !w.Tailscale.UpdateRequested {
		t.Fatalf("fleet does not show the pending request: %+v", w.Tailscale)
	}
	// The helper finished: the worker reports the update's end, and the request settles.
	clock = clock.Add(3 * time.Minute)
	done := studioOld
	done.Version, done.UpdateResult, done.UpdateState, done.CheckedAt = "1.106.5", "Tailscale 1.106.4 -> 1.106.5 (homebrew)", UpdateStateCurrent, clock
	if got := brokerSyncTailscale(srv, studio, done); got.UpdateTailscale {
		t.Fatal("still asked after the update finished")
	}
	if w, _ := fleetWorker(t, srv, "studio"); w.Tailscale.UpdateRequested || w.Tailscale.UpdateAvailable {
		t.Fatalf("fleet after the update = %+v", w.Tailscale)
	}

	// Everywhere: both workers asked, the control plane not (mac-1's update covers its Mac).
	rec = peerRequest(srv, http.MethodPost, "/api/v1/fleet/tailscale/update", "", "127.0.0.1:1", "operator")
	var fu FleetTailscaleUpdateResponse
	if rec.Code != http.StatusAccepted || json.Unmarshal(rec.Body.Bytes(), &fu) != nil || len(fu.Workers) != 2 || fu.ControlPlane || cp.requested != 0 ||
		!strings.Contains(fu.ControlPlaneNote, "mac-1") {
		t.Fatalf("fleet tailscale update: %d %s (cp requested %d)", rec.Code, rec.Body, cp.requested)
	}

	// A request nobody answers expires.
	clock = clock.Add(updateRequestTTL + time.Minute)
	if got := brokerSyncTailscale(srv, mac1, mac1Old); got.UpdateTailscale {
		t.Fatal("a request outlived its TTL")
	}
}

// A Mac grove can't update (App Store, an old root helper) is not asked; the answer says why, and
// only an operator reads the why.
func TestTailscaleUpdate_BlockedMacIsNotAskedAndSaysWhy(t *testing.T) {
	access, err := NewAccessStore(filepath.Join(t.TempDir(), "devices.json"))
	if err != nil {
		t.Fatal(err)
	}
	oc := &fakeOrchard{workers: []orchard.Worker{{Name: "mac-1"}}}
	cp := &fakeTailscale{rep: TailscaleReport{Variant: "homebrew", Version: "1.106.4", Latest: "1.106.5", Node: "cp.tail1234.ts.net"}}
	srv := newTestServer(oc, nil, &fakeDispatch{jobs: map[string]*dispatch.Job{}}, Options{Token: "operator", AccessStore: access, TailscaleUpdate: cp})
	mac1, _, _ := access.IssueJoinedBound("mac-1", []string{ScopeBroker}, Binding{IP: "127.0.0.1"})
	reader, _, _ := access.Issue("viewer", []string{ScopeRead})
	blocked := TailscaleReport{Variant: "appstore", Version: "1.106.4", Latest: "1.106.5", Node: "mac-1.tail1234.ts.net",
		UpdateBlocked: "the Mac App Store build updates only through the App Store"}
	brokerSyncTailscale(srv, mac1, blocked)

	rec := peerRequest(srv, http.MethodPost, "/api/v1/workers/mac-1/tailscale/update", "", "127.0.0.1:1", "operator")
	var one TailscaleUpdateResponse
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &one) != nil || one.Requested || !strings.Contains(one.Note, "App Store") {
		t.Fatalf("blocked update: %d %s", rec.Code, rec.Body)
	}
	if got := brokerSyncTailscale(srv, mac1, blocked); got.UpdateTailscale {
		t.Fatal("a blocked Mac was asked")
	}
	// The control plane is its own machine here: asked.
	rec = peerRequest(srv, http.MethodPost, "/api/v1/fleet/tailscale/update", "", "127.0.0.1:1", "operator")
	if rec.Code != http.StatusAccepted || cp.requested != 1 {
		t.Fatalf("fleet: %d %s, cp requested %d", rec.Code, rec.Body, cp.requested)
	}
	// A reader sees the versions, not the worker's words.
	frRec := peerRequest(srv, http.MethodGet, "/api/v1/fleet", "", "127.0.0.1:1", reader)
	if frRec.Code != http.StatusOK || strings.Contains(frRec.Body.String(), "App Store") || !strings.Contains(frRec.Body.String(), `"version":"1.106.4"`) {
		t.Fatalf("reader fleet: %d %s", frRec.Code, frRec.Body)
	}
}

func TestTailscaleReportHeadersAreCleanedAndCompared(t *testing.T) {
	h := http.Header{}
	TailscaleReport{Variant: "homebrew", Version: "1.106.4", UpdateError: "bad\x1b[31m\nthing"}.SetHeaders(h)
	r, ok := ParseTailscaleReport(h)
	if !ok || strings.ContainsAny(r.UpdateError, "\x1b\n") {
		t.Fatalf("report = %+v, %v", r, ok)
	}
	if _, ok := ParseTailscaleReport(http.Header{}); ok {
		t.Fatal("an empty header set parsed as a report")
	}
	for _, c := range []struct {
		latest, version string
		want            bool
	}{{"1.106.5", "1.106.4", true}, {"1.106.4", "1.106.4", false}, {"1.98.8", "1.106.4", false}, {"1.106.5", "", false}, {"x", "1.0.0", false}} {
		if got := (TailscaleReport{Latest: c.latest, Version: c.version}).UpdateAvailable(); got != c.want {
			t.Errorf("UpdateAvailable(%q, %q) = %v", c.latest, c.version, got)
		}
	}
}

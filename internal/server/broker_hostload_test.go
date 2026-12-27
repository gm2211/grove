package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gm2211/grove/internal/fleet"
	"github.com/gm2211/grove/internal/orchard"
	"github.com/gm2211/grove/internal/tsauth"
)

// A worker's own bound broker credential, and nothing else, says how loaded its Mac is; GET /fleet
// then shows an overloaded one, and why.
func TestBrokerSyncReportsTheHostLoad(t *testing.T) {
	h := newJoinHarness(t)
	now := time.Now()
	loads := &fleet.HostLoads{Now: func() time.Time { return now }}
	h.srv.opts.HostLoads = loads
	h.tail.nodes["100.64.0.20"] = tsauth.Identity{StableID: "nMAC1", Node: "mac-1.tail1234.ts.net"}
	h.tail.nodes["100.64.0.66"] = tsauth.Identity{StableID: "nEVIL", Node: "laptop.tail1234.ts.net"}
	got := h.join("mac-1", "100.64.0.20", false)

	sync := func(remote string, want int) {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/api/v1/broker/entries", nil)
		req.Host = "grove.tail1234.ts.net:6120"
		req.RemoteAddr = remote
		req.Header.Set("Authorization", "Bearer "+got.BrokerToken)
		GroveReport{Version: "0.1.124", HostLoad: &fleet.HostLoad{Cores: 10, Load5: 50.59, MemoryMiB: 32768, SwapMiB: 50900, Pressure: 2}}.SetHeaders(req.Header)
		rec := httptest.NewRecorder()
		h.srv.ServeHTTP(rec, req)
		if rec.Code != want {
			t.Fatalf("sync from %s: %d, want %d", remote, rec.Code, want)
		}
	}
	sync("100.64.0.66:5123", http.StatusForbidden)
	now = now.Add(5 * time.Minute)
	sync("100.64.0.20:5123", http.StatusOK)
	if _, over := loads.Overloaded("mac-1"); over {
		t.Fatal("one report held the worker back, so the refused one counted")
	}
	now = now.Add(5 * time.Minute)
	sync("100.64.0.20:5123", http.StatusOK)
	if _, over := loads.Overloaded("mac-1"); !over {
		t.Fatal("five minutes overloaded: want the worker held back")
	}
}

func TestFleet_ShowsAnOverloadedWorker(t *testing.T) {
	now := time.Now()
	loads := &fleet.HostLoads{Now: func() time.Time { return now }}
	for range 2 {
		loads.Observe("studio", fleet.HostLoad{Cores: 10, Load5: 50.59, MemoryMiB: 32768, SwapMiB: 50900, Pressure: 2})
		now = now.Add(5 * time.Minute)
	}
	srv := newTestServer(&fakeOrchard{workers: []orchard.Worker{{Name: "studio"}}}, &fakeNomad{}, &fakeDispatch{}, Options{Token: "secret", HostLoads: loads})
	req := httptest.NewRequest(http.MethodGet, "/api/v1/fleet", nil)
	req.Header.Set("Authorization", "Bearer secret")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	var resp FleetResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("%d %v", rec.Code, err)
	}
	if e := resp.Workers[0]; e.Status != "overloaded" || e.Overloaded == nil || e.Overloaded.Reason != "load 51 on 10 cores, 49 GiB swapped out with 32 GiB of memory" {
		t.Errorf("worker = %+v", e)
	}
	if len(resp.Problems) != 1 || resp.Problems[0].Kind != fleet.ProblemOverloaded || resp.Problems[0].Worker != "studio" {
		t.Errorf("problems = %+v", resp.Problems)
	}
}

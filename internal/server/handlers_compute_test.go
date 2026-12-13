package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gm2211/grove/internal/compute"
	"github.com/gm2211/grove/internal/dispatch"
)

func TestCompute_ListsOffersAndPoolLoad(t *testing.T) {
	offers := []compute.Offer{{Worker: "m5", Pool: "metal", GPU: compute.GPU{Backend: compute.BackendMetal, Unified: true, MemoryMiB: 131072, Count: 1}, UsableMemoryMiB: 73728, Online: true}}
	ds := &fakeDispatch{jobs: map[string]*dispatch.Job{
		"a": {ID: "a", Status: dispatch.StatusRunning, Request: dispatch.JobRequest{Pool: "metal", Env: map[string]string{"SECRET": "x"}}},
		"b": {ID: "b", Status: dispatch.StatusPending, Request: dispatch.JobRequest{Pool: "metal"}},
		"c": {ID: "c", Status: dispatch.StatusSuccess, Request: dispatch.JobRequest{Pool: "metal"}},
		"d": {ID: "d", Status: dispatch.StatusRunning, Request: dispatch.JobRequest{Pool: "linux"}},
	}}
	srv := newTestServer(nil, nil, ds, Options{Compute: func(context.Context) ([]compute.Offer, error) { return offers, nil }})
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/compute", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	if body := rec.Body.String(); strings.Contains(body, "SECRET") || strings.Contains(body, `"a"`) {
		t.Fatalf("a job leaked into /compute: %s", body)
	}
	var out ComputeResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Offers) != 1 || out.Offers[0].UsableMemoryMiB != 73728 {
		t.Fatalf("offers %+v", out.Offers)
	}
	if len(out.Pools) != 1 || out.Pools[0] != (ComputePool{Name: "metal", Backend: compute.BackendMetal, Running: 1, Pending: 1}) {
		t.Fatalf("pools %+v", out.Pools)
	}
}

func TestCompute_EmptyAndErrors(t *testing.T) {
	get := func(opts Options) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		newTestServer(nil, nil, nil, opts).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/compute", nil))
		return rec
	}
	if rec := get(Options{}); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("no catalog: %d", rec.Code)
	}
	if rec := get(Options{Compute: func(context.Context) ([]compute.Offer, error) { return nil, errors.New("orchard down") }}); rec.Code != http.StatusBadGateway {
		t.Errorf("catalog error: %d", rec.Code)
	}
	rec := get(Options{Compute: func(context.Context) ([]compute.Offer, error) { return nil, nil }})
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"offers":[]`) || !strings.Contains(rec.Body.String(), `"pools":[]`) {
		t.Errorf("empty: %d %s", rec.Code, rec.Body)
	}
}

// GET /compute is a read: any device credential may see what GPUs exist.
func TestCompute_IsARead(t *testing.T) {
	if got := requiredScope(httptest.NewRequest(http.MethodGet, "/compute", nil)); got != ScopeRead {
		t.Fatalf("scope %q", got)
	}
}

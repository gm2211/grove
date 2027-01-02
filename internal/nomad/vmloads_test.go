package nomad

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// VMLoads reports a ready node's VM busy or idle, a down node's VM busy only while it still holds
// a job that may be running, and leaves out the rest.
func TestVMLoads_DownNodeWithLiveAllocIsBusy(t *testing.T) {
	type node struct {
		status, vm string
		allocs     []string // client statuses, "status/desired" when Nomad wants it gone
	}
	nodes := map[string]node{
		"n-ready-idle":     {"ready", "linux-studio-0", []string{"complete"}},
		"n-ready-busy":     {"ready", "linux-studio-1", []string{"running"}},
		"n-ready-starting": {"ready", "linux-studio-2", []string{"complete", "pending"}},
		"n-ready-stopped":  {"ready", "linux-studio-3", []string{"pending/stop", "pending/evict"}},
		"n-ready-stopping": {"ready", "linux-studio-4", []string{"running/stop"}},
		"n-down-busy":      {"down", "macos-studio-0", []string{"unknown"}},
		"n-disc-pend":      {"disconnected", "macos-mbp-0", []string{"pending"}},
		"n-down-done":      {"down", "linux-mbp-0", []string{"complete", "failed"}},
		"n-down-none":      {"down", "linux-mbp-1", nil},
		"n-init":           {"initializing", "linux-mbp-2", nil},
	}
	infoAsked := map[string]bool{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		switch {
		case path == "/v1/nodes":
			var out []map[string]any
			for id, n := range nodes {
				out = append(out, map[string]any{"ID": id, "Status": n.status})
			}
			_ = json.NewEncoder(w).Encode(out)
		case strings.HasSuffix(path, "/allocations"):
			id := strings.TrimSuffix(strings.TrimPrefix(path, "/v1/node/"), "/allocations")
			out := []map[string]any{}
			for _, s := range nodes[id].allocs {
				client, desired, ok := strings.Cut(s, "/")
				if !ok {
					desired = "run"
				}
				out = append(out, map[string]any{"ClientStatus": client, "DesiredStatus": desired})
			}
			_ = json.NewEncoder(w).Encode(out)
		case strings.HasPrefix(path, "/v1/node/"):
			id := strings.TrimPrefix(path, "/v1/node/")
			infoAsked[id] = true
			_ = json.NewEncoder(w).Encode(map[string]any{"ID": id, "Status": nodes[id].status, "Meta": map[string]string{"vm": nodes[id].vm}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c, err := New(srv.URL, "")
	if err != nil {
		t.Fatal(err)
	}
	got, err := c.(NodeLoads).VMLoads(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{
		"linux-studio-0": false,
		"linux-studio-1": true,
		"linux-studio-2": true,
		"linux-studio-3": false,
		"linux-studio-4": true,
		"macos-studio-0": true,
		"macos-mbp-0":    true,
	}
	if len(got) != len(want) {
		t.Fatalf("VMLoads = %v, want %v", got, want)
	}
	for vm, b := range want {
		if v, ok := got[vm]; !ok || v != b {
			t.Errorf("VMLoads[%s] = %v (present %v), want %v", vm, v, ok, b)
		}
	}
	// A test job is left out only where a job is plainly running, not merely being set up.
	running, err := c.(RunningVMs).RunningVMs(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for vm, want := range map[string]bool{"linux-studio-1": true, "linux-studio-2": false, "linux-studio-4": true, "macos-mbp-0": false} {
		if running[vm] != want {
			t.Errorf("RunningVMs[%s] = %v, want %v", vm, running[vm], want)
		}
	}
	for _, id := range []string{"n-down-done", "n-down-none", "n-init"} {
		if infoAsked[id] {
			t.Errorf("asked for %s's info though it holds no live job", id)
		}
	}
}

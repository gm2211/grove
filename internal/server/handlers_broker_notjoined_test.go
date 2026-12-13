package server

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gm2211/grove/internal/fleet"
)

// A bound worker's broker poll carries its own not-joined VMs (with the fix) and nobody else's;
// an unbound credential gets none.
func TestBrokerEntries_NotJoinedIsOnlyTheBoundWorkersOwn(t *testing.T) {
	dir := t.TempDir()
	access, err := NewAccessStore(filepath.Join(dir, "devices.json"))
	if err != nil {
		t.Fatal(err)
	}
	srv := newTestServer(nil, nil, &fakeDispatch{}, Options{Token: "operator", AccessStore: access})
	since := time.Date(2026, 12, 13, 5, 0, 0, 0, time.UTC)
	srv.fleetReconcile.SetNotJoinedByWorker(map[string][]fleet.Problem{
		"mac-1": {{Kind: fleet.ProblemNotJoined, VM: "vm-a", Worker: "mac-1", Since: since, Reason: "connection refused"}},
		"mac-2": {{Kind: fleet.ProblemNotJoined, VM: "vm-b", Worker: "mac-2", Since: since}},
	})
	mac1, _, _ := access.IssueJoinedBound("mac-1", []string{ScopeBroker}, Binding{IP: "127.0.0.1"})

	_, got := brokerSync(srv, mac1, GroveReport{Version: "0.1.90", UpdateMode: UpdateModeAuto})
	if len(got.NotJoined) != 1 || got.NotJoined[0].VM != "vm-a" || got.NotJoined[0].Reason != "connection refused" {
		t.Fatalf("NotJoined = %+v, want only mac-1's vm-a", got.NotJoined)
	}
	if got.NotJoined[0].Fix != "grove doctor --fix" || got.NotJoined[0].Grove != "0.1.90" {
		t.Fatalf("fix/grove = %q/%q", got.NotJoined[0].Fix, got.NotJoined[0].Grove)
	}

	path := filepath.Join(dir, "legacy.json")
	const token = "legacy-token"
	legacy := `{"version":1,"credentials":[{"id":"aaaa","name":"mac-1","scopes":["broker"],"source":"join",` +
		`"createdAt":"2026-01-01T00:00:00Z","tokenHash":"` + hashToken(token) + `"}]}`
	if err := os.WriteFile(path, []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	old, err := NewAccessStore(path)
	if err != nil {
		t.Fatal(err)
	}
	srv2 := newTestServer(nil, nil, &fakeDispatch{}, Options{Token: "operator", AccessStore: old})
	srv2.fleetReconcile.SetNotJoinedByWorker(map[string][]fleet.Problem{
		"mac-1": {{Kind: fleet.ProblemNotJoined, VM: "vm-a", Worker: "mac-1"}},
	})
	req := httptest.NewRequest(http.MethodGet, "/api/v1/broker/entries", nil)
	req.RemoteAddr = "100.64.0.99:1"
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	srv2.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("unbound: %d %s", rec.Code, rec.Body)
	}
	if got := rec.Body.String(); strings.Contains(got, "notJoined") {
		t.Fatalf("an unbound credential got a not-joined report: %s", got)
	}
}

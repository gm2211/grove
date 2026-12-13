package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gm2211/grove/internal/fleet"
)

const rejoinID1 = "0123456789abcdef0123456789abcdef"
const rejoinID2 = "fedcba9876543210fedcba9876543210"

func brokerSyncRequest(srv *Server, token, request string) (int, BrokerEntriesResponse, string) {
	req := httptest.NewRequest(http.MethodGet, "/api/v1/broker/entries", nil)
	req.Host = "grove.tail1234.ts.net:6120"
	req.RemoteAddr = "127.0.0.1:1"
	req.Header.Set("Authorization", "Bearer "+token)
	GroveReport{Version: "0.1.94", UpdateMode: UpdateModeAuto}.SetHeaders(req.Header)
	if request != "" {
		req.Header.Set(WorkerRequestHeader, request)
	}
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	var got BrokerEntriesResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &got)
	return rec.Code, got, rec.Body.String()
}

func TestBrokerEntries_VMsAndRejoinAreTheBoundWorkersOwn(t *testing.T) {
	access, err := NewAccessStore(filepath.Join(t.TempDir(), "devices.json"))
	if err != nil {
		t.Fatal(err)
	}
	rej := &fleet.RejoinRequests{}
	srv := newTestServer(nil, nil, &fakeDispatch{}, Options{Token: "operator", AccessStore: access, Rejoins: rej})
	srv.fleetReconcile.SetNotJoinedByWorker(map[string][]fleet.Problem{
		"mac-1": {{Kind: fleet.ProblemNotJoined, VM: "vm-a", Worker: "mac-1", Since: time.Now().Add(-time.Hour)}},
		"mac-2": {{Kind: fleet.ProblemNotJoined, VM: "vm-b", Worker: "mac-2"}},
	})
	srv.fleetReconcile.SetWorkerVMs(map[string][]fleet.WorkerVM{
		"mac-1": {{Name: "vm-a", Status: "running"}},
		"mac-2": {{Name: "vm-b", Status: "running", NodeReady: true}},
	})
	mac1, _, _ := access.IssueJoinedBound("mac-1", []string{ScopeBroker}, Binding{IP: "127.0.0.1"})

	// A malformed or foreign header is ignored.
	for _, bad := range []string{"rejoin=XYZ", "rejoin=" + strings.ToUpper(rejoinID1), "rejoin=" + rejoinID1 + "0", "probe=" + rejoinID1, "rejoin=" + rejoinID1 + ", x"} {
		_, got, _ := brokerSyncRequest(srv, mac1, bad)
		if got.Rejoin != nil {
			t.Fatalf("header %q was answered: %+v", bad, got.Rejoin)
		}
	}
	if len(rej.Names("mac-1")) != 0 {
		t.Fatal("a malformed header recorded a request")
	}

	code, got, body := brokerSyncRequest(srv, mac1, "rejoin="+rejoinID1)
	if code != 200 || got.Rejoin == nil || !got.Rejoin.Accepted || got.Rejoin.ID != rejoinID1 || len(got.Rejoin.VMs) != 1 || got.Rejoin.VMs[0] != "vm-a" {
		t.Fatalf("answer = %d %+v", code, got.Rejoin)
	}
	if len(got.VMs) != 1 || got.VMs[0].Name != "vm-a" {
		t.Fatalf("VMs = %+v, want only mac-1's", got.VMs)
	}
	if strings.Contains(body, "vm-b") || strings.Contains(strings.ToLower(body), "token") {
		t.Fatalf("answer leaks another worker's VM or a credential: %s", body)
	}
	if names := rej.Names("mac-1"); len(names) != 1 || names[0] != "vm-a" {
		t.Fatalf("snapshot = %v", names)
	}

	// The same id again returns the stored answer and never runs again, even once the rate limit
	// would have lapsed and a second VM is stuck.
	srv.fleetReconcile.SetNotJoinedByWorker(map[string][]fleet.Problem{
		"mac-1": {{Kind: fleet.ProblemNotJoined, VM: "vm-a", Worker: "mac-1"}, {Kind: fleet.ProblemNotJoined, VM: "vm-c", Worker: "mac-1"}},
	})
	_, again, _ := brokerSyncRequest(srv, mac1, "rejoin="+rejoinID1)
	if again.Rejoin == nil || !again.Rejoin.Accepted || len(again.Rejoin.VMs) != 1 {
		t.Fatalf("repeat = %+v, want the stored answer", again.Rejoin)
	}
	// A new id inside the interval is refused with a note.
	_, second, _ := brokerSyncRequest(srv, mac1, "rejoin="+rejoinID2)
	if second.Rejoin == nil || second.Rejoin.Accepted || second.Rejoin.Note == "" || second.Rejoin.ID != rejoinID2 {
		t.Fatalf("second = %+v", second.Rejoin)
	}
}

func TestBrokerEntries_RejoinNothingStuckAndNoStore(t *testing.T) {
	access, _ := NewAccessStore(filepath.Join(t.TempDir(), "devices.json"))
	srv := newTestServer(nil, nil, &fakeDispatch{}, Options{Token: "operator", AccessStore: access, Rejoins: &fleet.RejoinRequests{}})
	mac1, _, _ := access.IssueJoinedBound("mac-1", []string{ScopeBroker}, Binding{IP: "127.0.0.1"})
	_, got, _ := brokerSyncRequest(srv, mac1, "rejoin="+rejoinID1)
	if got.Rejoin == nil || got.Rejoin.Accepted || !strings.Contains(got.Rejoin.Note, "no VM") {
		t.Fatalf("nothing stuck: %+v", got.Rejoin)
	}
	srv2 := newTestServer(nil, nil, &fakeDispatch{}, Options{Token: "operator", AccessStore: access})
	_, got, _ = brokerSyncRequest(srv2, mac1, "rejoin="+rejoinID2)
	if got.Rejoin == nil || got.Rejoin.Accepted {
		t.Fatalf("no rejoin store: %+v", got.Rejoin)
	}
}

func TestBrokerEntries_GPUNodeAndUnboundGetNoVMsOrRejoin(t *testing.T) {
	dir := t.TempDir()
	access, _ := NewAccessStore(filepath.Join(dir, "devices.json"))
	rej := &fleet.RejoinRequests{}
	srv := newTestServer(nil, nil, &fakeDispatch{}, Options{Token: "operator", AccessStore: access, Rejoins: rej})
	problems := map[string][]fleet.Problem{"g-windows": {{Kind: fleet.ProblemNotJoined, VM: "vm-g", Worker: "g-windows"}}}
	srv.fleetReconcile.SetNotJoinedByWorker(problems)
	srv.fleetReconcile.SetWorkerVMs(map[string][]fleet.WorkerVM{"g-windows": {{Name: "vm-g"}}})
	gpu, _, err := access.IssueJoinedBoundRole("g-windows", []string{ScopeBroker}, Binding{IP: "127.0.0.1"}, RoleGPUNode)
	if err != nil {
		t.Fatal(err)
	}
	_, got, _ := brokerSyncRequest(srv, gpu, "rejoin="+rejoinID1)
	if got.Rejoin != nil || len(got.VMs) != 0 {
		t.Fatalf("a GPU node got %+v %+v", got.Rejoin, got.VMs)
	}

	const token = "legacy-token"
	path := filepath.Join(dir, "legacy.json")
	legacy := `{"version":1,"credentials":[{"id":"aaaa","name":"g-windows","scopes":["broker"],"source":"join",` +
		`"createdAt":"2026-01-01T00:00:00Z","tokenHash":"` + hashToken(token) + `"}]}`
	if err := os.WriteFile(path, []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	old, _ := NewAccessStore(path)
	srv2 := newTestServer(nil, nil, &fakeDispatch{}, Options{Token: "operator", AccessStore: old, Rejoins: rej})
	srv2.fleetReconcile.SetNotJoinedByWorker(problems)
	srv2.fleetReconcile.SetWorkerVMs(map[string][]fleet.WorkerVM{"g-windows": {{Name: "vm-g"}}})
	req := httptest.NewRequest(http.MethodGet, "/api/v1/broker/entries", nil)
	req.RemoteAddr = "100.64.0.99:1"
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set(WorkerRequestHeader, "rejoin="+rejoinID1)
	rec := httptest.NewRecorder()
	srv2.ServeHTTP(rec, req)
	if rec.Code != 200 || strings.Contains(rec.Body.String(), "rejoin") || strings.Contains(rec.Body.String(), `"vms"`) {
		t.Fatalf("unbound: %d %s", rec.Code, rec.Body)
	}
	if len(rej.Names("g-windows")) != 0 {
		t.Fatal("a GPU or unbound credential recorded a rebuild request")
	}
}

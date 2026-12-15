package server

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/gm2211/grove/internal/fleet"
	"github.com/gm2211/grove/internal/nomadprobe"
)

type fakeProber struct {
	mu    sync.Mutex
	calls [][2]string
}

func (f *fakeProber) Request(worker, id string) nomadprobe.Result {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, [2]string{worker, id})
	return nomadprobe.Result{ID: id, Done: true, VMs: []nomadprobe.VMResult{{VM: worker + "-vm", Status: nomadprobe.StatusOK}}}
}

func TestParseWorkerRequest(t *testing.T) {
	cases := []struct {
		in            string
		rejoin, probe string
	}{
		{"rejoin=" + rejoinID1, rejoinID1, ""},
		{"probe=" + rejoinID1, "", rejoinID1},
		{"rejoin=" + rejoinID1 + ",probe=" + rejoinID2, rejoinID1, rejoinID2},
		{"probe=" + rejoinID2 + ",rejoin=" + rejoinID1, rejoinID1, rejoinID2},
		{"", "", ""},
		{"probe=", "", ""},
		{"probe=XYZ", "", ""},
		{"probe=" + strings.ToUpper(rejoinID1) + "A", "", ""},
		{"probe=" + rejoinID1 + "0", "", ""},
		{"probe=" + rejoinID1 + ",", "", ""},
		{"probe=" + rejoinID1 + ", rejoin=" + rejoinID2, "", ""},
		{"probe=" + rejoinID1 + ",probe=" + rejoinID2, "", ""},
		{"rejoin=" + rejoinID1 + ",rejoin=" + rejoinID2, "", ""},
		{"rejoin=" + rejoinID1 + ",probe=" + rejoinID2 + ",probe=" + rejoinID2, "", ""},
		{"probe=" + rejoinID1 + ";x=1", "", ""},
		{"Probe=" + rejoinID1, "", ""},
		{"probe = " + rejoinID1, "", ""},
	}
	for _, c := range cases {
		if got := parseWorkerRequest(c.in); got.rejoin != c.rejoin || got.probe != c.probe || got.ssh != "" {
			t.Errorf("%q = %+v, want (%q, %q)", c.in, got, c.rejoin, c.probe)
		}
	}
}

func TestBrokerEntries_ProbeIsTheBoundWorkersOwn(t *testing.T) {
	access, _ := NewAccessStore(filepath.Join(t.TempDir(), "devices.json"))
	prober := &fakeProber{}
	srv := newTestServer(nil, nil, &fakeDispatch{}, Options{Token: "operator", AccessStore: access, NomadProbe: prober, Rejoins: &fleet.RejoinRequests{}})
	mac1, _, _ := access.IssueJoinedBound("mac-1", []string{ScopeBroker}, Binding{IP: "127.0.0.1"})

	// No header: no answer, and nothing ran.
	if _, got, _ := brokerSyncRequest(srv, mac1, ""); got.Probe != nil || len(prober.calls) != 0 {
		t.Fatalf("no request: %+v %v", got.Probe, prober.calls)
	}
	// A malformed header asks for nothing.
	for _, bad := range []string{"probe=XYZ", "probe=" + strings.ToUpper(rejoinID1) + "A", "probe=" + rejoinID1 + ",probe=" + rejoinID2, "probe=" + rejoinID1 + ", x", "probe=" + rejoinID1 + "0"} {
		if _, got, _ := brokerSyncRequest(srv, mac1, bad); got.Probe != nil || got.Rejoin != nil {
			t.Fatalf("header %q was answered: %+v %+v", bad, got.Probe, got.Rejoin)
		}
	}
	if len(prober.calls) != 0 {
		t.Fatalf("a malformed header ran a probe: %v", prober.calls)
	}
	// The worker is the credential's, whatever else the request says.
	code, got, body := brokerSyncRequest(srv, mac1, "probe="+rejoinID1)
	if code != 200 || got.Probe == nil || got.Probe.ID != rejoinID1 || !got.Probe.Done || len(got.Probe.VMs) != 1 || got.Probe.VMs[0].VM != "mac-1-vm" {
		t.Fatalf("answer = %d %+v", code, got.Probe)
	}
	if got.Rejoin != nil {
		t.Errorf("a probe request got a rejoin answer: %+v", got.Rejoin)
	}
	if strings.Contains(strings.ToLower(body), "token") {
		t.Errorf("the answer carries a credential: %s", body)
	}
	if len(prober.calls) != 1 || prober.calls[0] != [2]string{"mac-1", rejoinID1} {
		t.Fatalf("calls = %v", prober.calls)
	}
	// Both kinds at once answer both.
	_, both, _ := brokerSyncRequest(srv, mac1, "rejoin="+rejoinID2+",probe="+rejoinID2)
	if both.Probe == nil || both.Rejoin == nil || both.Probe.ID != rejoinID2 || both.Rejoin.ID != rejoinID2 {
		t.Fatalf("both = %+v %+v", both.Probe, both.Rejoin)
	}
}

func TestBrokerEntries_ProbeNeverForGPUNodesOrUnboundCredentials(t *testing.T) {
	dir := t.TempDir()
	access, _ := NewAccessStore(filepath.Join(dir, "devices.json"))
	prober := &fakeProber{}
	srv := newTestServer(nil, nil, &fakeDispatch{}, Options{Token: "operator", AccessStore: access, NomadProbe: prober})
	gpu, _, err := access.IssueJoinedBoundRole("g-windows", []string{ScopeBroker}, Binding{IP: "127.0.0.1"}, RoleGPUNode)
	if err != nil {
		t.Fatal(err)
	}
	if _, got, _ := brokerSyncRequest(srv, gpu, "probe="+rejoinID1); got.Probe != nil {
		t.Fatalf("a GPU node got %+v", got.Probe)
	}

	const token = "legacy-token"
	path := filepath.Join(dir, "legacy.json")
	legacy := `{"version":1,"credentials":[{"id":"aaaa","name":"mac-9","scopes":["broker"],"source":"join",` +
		`"createdAt":"2026-01-01T00:00:00Z","tokenHash":"` + hashToken(token) + `"}]}`
	if err := os.WriteFile(path, []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	old, _ := NewAccessStore(path)
	srv2 := newTestServer(nil, nil, &fakeDispatch{}, Options{Token: "operator", AccessStore: old, NomadProbe: prober})
	req := httptest.NewRequest(http.MethodGet, "/api/v1/broker/entries", nil)
	req.RemoteAddr = "100.64.0.99:1"
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set(WorkerRequestHeader, "probe="+rejoinID1)
	rec := httptest.NewRecorder()
	srv2.ServeHTTP(rec, req)
	if rec.Code != 200 || strings.Contains(rec.Body.String(), `"probe"`) {
		t.Fatalf("unbound: %d %s", rec.Code, rec.Body)
	}
	// Neither the operator token nor a non-broker credential reaches the route at all.
	op := httptest.NewRequest(http.MethodGet, "/api/v1/broker/entries", nil)
	op.Header.Set("Authorization", "Bearer operator")
	op.Header.Set(WorkerRequestHeader, "probe="+rejoinID1)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, op)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("operator token: %d", rec.Code)
	}
	if len(prober.calls) != 0 {
		t.Fatalf("a probe ran for %v", prober.calls)
	}
}

func TestBrokerEntries_ProbeWithoutARunnerIsRefused(t *testing.T) {
	access, _ := NewAccessStore(filepath.Join(t.TempDir(), "devices.json"))
	srv := newTestServer(nil, nil, &fakeDispatch{}, Options{Token: "operator", AccessStore: access})
	mac1, _, _ := access.IssueJoinedBound("mac-1", []string{ScopeBroker}, Binding{IP: "127.0.0.1"})
	_, got, _ := brokerSyncRequest(srv, mac1, "probe="+rejoinID1)
	if got.Probe == nil || !got.Probe.Done || !got.Probe.Refused || got.Probe.Note == "" {
		t.Fatalf("answer = %+v", got.Probe)
	}
}

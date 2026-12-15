package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gm2211/grove/internal/sshprobe"
)

type fakeSSH struct {
	mu    sync.Mutex
	calls [][4]string // worker, account, addr, id
	res   sshprobe.Result
}

func (f *fakeSSH) Request(worker, account, addr, id string) sshprobe.Result {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, [4]string{worker, account, addr, id})
	r := f.res
	r.ID, r.Done, r.Account = id, true, account
	return r
}

func (f *fakeSSH) Latest(worker string) (sshprobe.Result, time.Time, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.calls) == 0 {
		return sshprobe.Result{}, time.Time{}, false
	}
	r := f.res
	r.Done, r.Account = true, f.calls[len(f.calls)-1][1]
	return r, time.Unix(1700000000, 0), true
}

func sshPoll(srv *Server, token, from, account, request string) (BrokerEntriesResponse, string) {
	req := httptest.NewRequest(http.MethodGet, "/api/v1/broker/entries?addr=100.64.9.9", nil)
	req.RemoteAddr = from + ":1"
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-Forwarded-For", "100.64.9.9")
	GroveReport{Version: "0.1.99", UpdateMode: UpdateModeAuto, Account: account}.SetHeaders(req.Header)
	if request != "" {
		req.Header.Set(WorkerRequestHeader, request)
	}
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	var got BrokerEntriesResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &got)
	return got, rec.Body.String()
}

func TestParseWorkerRequest_SSH(t *testing.T) {
	a, b, c := rejoinID1, rejoinID2, strings.Repeat("c", 32)
	for _, tc := range []struct {
		in   string
		want workerRequest
	}{
		{"ssh=" + a, workerRequest{ssh: a}},
		{"rejoin=" + a + ",probe=" + b + ",ssh=" + c, workerRequest{rejoin: a, probe: b, ssh: c}},
		{"ssh=" + a + ",rejoin=" + b, workerRequest{rejoin: b, ssh: a}},
		{"ssh=" + a + ",ssh=" + b, workerRequest{}},
		{"ssh=" + a + ",probe=" + b + ",ssh=" + c, workerRequest{}},
		{"ssh=" + a + ",probe=" + b + ",rejoin=" + c + ",rejoin=" + c, workerRequest{}},
		{"ssh=" + strings.ToUpper(a) + "A", workerRequest{}},
		{"ssh=" + a + " ", workerRequest{}},
		{"ssh=" + a + ", probe=" + b, workerRequest{}},
		{"SSH=" + a, workerRequest{}},
		{"ssh=" + a + "0", workerRequest{}},
		{"ssh=", workerRequest{}},
		{"ssh=" + a + ",", workerRequest{}},
		{"ssh=" + a + ",host=x", workerRequest{}},
	} {
		if got := parseWorkerRequest(tc.in); got != tc.want {
			t.Errorf("%q = %+v, want %+v", tc.in, got, tc.want)
		}
	}
}

func TestBrokerEntries_SSHUsesTheBindingAndTheReportedAccount(t *testing.T) {
	access, _ := NewAccessStore(filepath.Join(t.TempDir(), "devices.json"))
	ssh := &fakeSSH{res: sshprobe.Result{Status: sshprobe.StatusOK}}
	srv := newTestServer(nil, nil, &fakeDispatch{}, Options{Token: "operator", AccessStore: access, SSHProbe: ssh})
	mac1, _, _ := access.IssueJoinedBound("mac-1", []string{ScopeBroker}, Binding{IP: "100.64.7.7"})

	if got, _ := sshPoll(srv, mac1, "100.64.7.7", "argos", ""); got.SSH != nil || len(ssh.calls) != 0 {
		t.Fatalf("no request ran something: %+v %v", got.SSH, ssh.calls)
	}
	if got, _ := sshPoll(srv, mac1, "100.64.7.7", "argos", "ssh=XYZ"); got.SSH != nil || len(ssh.calls) != 0 {
		t.Fatalf("a malformed request ran something: %+v %v", got.SSH, ssh.calls)
	}
	got, _ := sshPoll(srv, mac1, "100.64.7.7", "argos", "ssh="+rejoinID1)
	if got.SSH == nil || got.SSH.ID != rejoinID1 || got.SSH.Status != sshprobe.StatusOK {
		t.Fatalf("answer = %+v", got.SSH)
	}
	// The worker, address and account are the control plane's records: the credential's name, its
	// binding and the grove report; nothing the request carries (a forwarded address, a query).
	if len(ssh.calls) != 1 || ssh.calls[0] != [4]string{"mac-1", "argos", "100.64.7.7", rejoinID1} {
		t.Fatalf("calls = %v", ssh.calls)
	}
	if got.Probe != nil || got.Rejoin != nil {
		t.Errorf("an ssh request got other answers: %+v %+v", got.Probe, got.Rejoin)
	}
}

func TestBrokerEntries_SSHNeverForGPUNodesOrUnboundCredentials(t *testing.T) {
	dir := t.TempDir()
	access, _ := NewAccessStore(filepath.Join(dir, "devices.json"))
	ssh := &fakeSSH{}
	srv := newTestServer(nil, nil, &fakeDispatch{}, Options{Token: "operator", AccessStore: access, SSHProbe: ssh})
	gpu, _, err := access.IssueJoinedBoundRole("g-windows", []string{ScopeBroker}, Binding{IP: "100.64.7.8"}, RoleGPUNode)
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := sshPoll(srv, gpu, "100.64.7.8", "argos", "ssh="+rejoinID1); got.SSH != nil {
		t.Fatalf("a GPU node got %+v", got.SSH)
	}
	// A credential with no binding is no machine the control plane may ssh to.
	unbound, _, err := access.IssueJoinedBound("mac-9", []string{ScopeBroker}, Binding{})
	if err != nil {
		t.Skipf("this store issues no unbound credential: %v", err)
	}
	if got, _ := sshPoll(srv, unbound, "100.64.7.9", "argos", "ssh="+rejoinID1); got.SSH != nil {
		t.Fatalf("an unbound credential got %+v", got.SSH)
	}
	// Neither does the operator token reach the route.
	op := httptest.NewRequest(http.MethodGet, "/api/v1/broker/entries", nil)
	op.Header.Set("Authorization", "Bearer operator")
	op.Header.Set(WorkerRequestHeader, "ssh="+rejoinID1)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, op)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("operator token: %d", rec.Code)
	}
	if len(ssh.calls) != 0 {
		t.Fatalf("something ran for %v", ssh.calls)
	}
}

func TestBrokerEntries_SSHWithoutAProberIsUnavailable(t *testing.T) {
	access, _ := NewAccessStore(filepath.Join(t.TempDir(), "devices.json"))
	srv := newTestServer(nil, nil, &fakeDispatch{}, Options{Token: "operator", AccessStore: access})
	mac1, _, _ := access.IssueJoinedBound("mac-1", []string{ScopeBroker}, Binding{IP: "100.64.7.7"})
	got, _ := sshPoll(srv, mac1, "100.64.7.7", "argos", "ssh="+rejoinID1)
	if got.SSH == nil || !got.SSH.Done || got.SSH.Status != sshprobe.StatusUnavailable {
		t.Fatalf("answer = %+v", got.SSH)
	}
}

func TestFleet_WorkerSSHLineHasNoSecretsAndHidesDetailFromNonOperators(t *testing.T) {
	ssh := &fakeSSH{res: sshprobe.Result{Status: sshprobe.StatusPolicy, Detail: "the tailnet policy does not let the control plane SSH as this account", Fix: "do it"}}
	ssh.calls = append(ssh.calls, [4]string{"mac-1", "argos", "100.64.7.7", rejoinID1})
	srv := newTestServer(nil, nil, &fakeDispatch{}, Options{Token: "operator", SSHProbe: ssh})
	if e := srv.workerSSH("mac-1", true); e == nil || e.Status != "policy" || e.Account != "argos" || e.Detail == "" || e.Fix != "do it" {
		t.Fatalf("operator: %+v", e)
	}
	if e := srv.workerSSH("mac-1", false); e == nil || e.Detail != "" || e.Status != "policy" {
		t.Fatalf("other: %+v", e)
	}
	none := newTestServer(nil, nil, &fakeDispatch{}, Options{Token: "operator"})
	if e := none.workerSSH("mac-1", true); e != nil {
		t.Fatalf("no prober: %+v", e)
	}
}

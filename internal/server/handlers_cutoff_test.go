package server

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gm2211/grove/internal/cutoff"
	"github.com/gm2211/grove/internal/dispatch"
	"github.com/gm2211/grove/internal/nomad"
	"github.com/gm2211/grove/internal/orchard"
	"github.com/gm2211/grove/internal/snooze"
)

type cutoffFixture struct {
	srv      *Server
	oc       *fakeOrchard
	nc       *fakeNomad
	ds       *fakeDispatch
	access   *AccessStore
	pauses   *snooze.Store
	cut      *cutoff.Store
	broker   string // mac-1's broker token
	client   string // mac-1's client token
	laptop   string // a client Mac's join credential
	ci       string // an operator-issued dispatch credential (no node's)
	argos    string // an emergency:cutoff credential
	brokerID string
}

func newCutoffFixture(t *testing.T) *cutoffFixture {
	t.Helper()
	dir := t.TempDir()
	access, err := NewAccessStore(filepath.Join(dir, "devices.json"))
	if err != nil {
		t.Fatal(err)
	}
	pauses, err := snooze.NewStore(filepath.Join(dir, "pauses.json"))
	if err != nil {
		t.Fatal(err)
	}
	cut, err := cutoff.Open(filepath.Join(dir, "cutoff.json"))
	if err != nil {
		t.Fatal(err)
	}
	f := &cutoffFixture{access: access, pauses: pauses, cut: cut}
	var p Principal
	f.broker, p, _ = access.IssueJoinedBound("mac-1", []string{ScopeBroker}, Binding{IP: "192.0.2.1"})
	f.brokerID = p.ID
	var clientP Principal
	f.client, clientP, _ = access.IssueJoined("mac-1", []string{ScopeRead, ScopeBuild, SnoozeScope("mac-1")})
	f.laptop, _, _ = access.IssueJoined("laptop", []string{ScopeRead, ScopeBuild})
	f.ci, _, _ = access.Issue("ci-bot", []string{ScopeRead, ScopeDispatch})
	f.argos, _, _ = access.Issue("argos", []string{ScopeCutoff})

	f.oc = &fakeOrchard{
		workers: []orchard.Worker{{Name: "mac-1"}, {Name: "mac-2"}},
		vms:     []orchard.VM{{Name: "shared-mac-1-0", Worker: "mac-1"}, {Name: "shared-mac-2-0", Worker: "mac-2"}},
	}
	f.nc = &fakeNomad{nodes: []nomad.Node{
		{ID: "n1", Name: "shared-mac-1-0"},
		{ID: "n2", Name: "x", Meta: map[string]string{"vm": "shared-mac-2-0"}},
		{ID: "host", Name: "control-plane"},
	}}
	f.ds = &fakeDispatch{jobs: map[string]*dispatch.Job{
		"run":  {ID: "run", Status: dispatch.StatusRunning, Request: dispatch.JobRequest{SubmittedBy: clientP.ID}},
		"wait": {ID: "wait", Status: dispatch.StatusPending},
		"done": {ID: "done", Status: dispatch.StatusSuccess},
	}}
	f.srv = newTestServer(f.oc, f.nc, f.ds, Options{
		Token: "operator-secret", AccessStore: access, Pauses: pauses, Cutoff: cut,
		IssueWorkerBootstrap: func(context.Context, string) (string, error) { return "worker-bootstrap", nil },
	})
	return f
}

func (f *cutoffFixture) do(method, path, token, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	f.srv.ServeHTTP(rec, req)
	return rec
}

func (f *cutoffFixture) engage(t *testing.T, token string) CutoffReport {
	t.Helper()
	rec := f.do(http.MethodPost, "/api/v1/emergency/cutoff", token, `{"confirm":"CUT OFF","reason":"drill"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("engage status=%d body=%s", rec.Code, rec.Body.String())
	}
	var report CutoffReport
	if err := json.Unmarshal(rec.Body.Bytes(), &report); err != nil {
		t.Fatal(err)
	}
	return report
}

func TestCutoff_RefusesWithoutConfirmation(t *testing.T) {
	f := newCutoffFixture(t)
	for _, body := range []string{`{}`, `{"confirm":"cut off"}`, `{"confirm":"yes"}`} {
		if rec := f.do(http.MethodPost, "/api/v1/emergency/cutoff", "operator-secret", body); rec.Code != http.StatusBadRequest {
			t.Fatalf("%s: status=%d, want 400", body, rec.Code)
		}
	}
	if f.cut.Status().Engaged() || len(f.oc.pauseCalls) != 0 {
		t.Fatal("an unconfirmed request must change nothing")
	}
	if _, ok := f.access.Authenticate(f.broker); !ok {
		t.Fatal("an unconfirmed request must not revoke anything")
	}
}

func TestCutoff_SeversEveryNodeAndKeepsTheOperator(t *testing.T) {
	f := newCutoffFixture(t)
	report := f.engage(t, "operator-secret")

	// Every node credential is gone; the operator's own and an orchestrator's are not.
	for name, token := range map[string]string{"broker": f.broker, "worker client": f.client, "client Mac": f.laptop} {
		if _, ok := f.access.Authenticate(token); ok {
			t.Errorf("%s credential still authenticates after the cutoff", name)
		}
	}
	for name, token := range map[string]string{"ci-bot": f.ci, "argos": f.argos} {
		if _, ok := f.access.Authenticate(token); !ok {
			t.Errorf("%s credential (no node's) was revoked", name)
		}
	}
	if got := f.do(http.MethodGet, "/api/v1/fleet", "operator-secret", ""); got.Code != http.StatusOK {
		t.Fatalf("operator locked out after the cutoff: %d", got.Code)
	}
	if len(report.RevokedCredentials) != 3 {
		t.Errorf("revoked %d credentials, want 3: %+v", len(report.RevokedCredentials), report.RevokedCredentials)
	}

	// Jobs, Nomad, Orchard.
	if !slices.Equal(report.CanceledJobs, []string{"run", "wait"}) {
		t.Errorf("canceled jobs = %v, want the pending and running ones", report.CanceledJobs)
	}
	if !slices.Equal(report.DrainedNodes, []string{"shared-mac-1-0", "x"}) {
		t.Errorf("drained = %v, want every VM node and not the control plane's own", report.DrainedNodes)
	}
	if !slices.Equal(report.DeletedVMs, []string{"shared-mac-1-0", "shared-mac-2-0"}) {
		t.Errorf("deleted VMs = %v", report.DeletedVMs)
	}
	if !slices.Equal(report.PausedWorkers, []string{"mac-1", "mac-2"}) {
		t.Errorf("paused = %v", report.PausedWorkers)
	}
	for _, w := range []string{"mac-1", "mac-2"} {
		if e := f.pauses.Get(w); e.Operator == nil || e.Operator.By != cutoffPauseBy {
			t.Errorf("%s paused with no cutoff reason on record: %+v", w, e)
		}
		if !f.cut.Severed(w) {
			t.Errorf("%s not recorded as severed", w)
		}
	}
	if f.cut.Severed("laptop") {
		t.Error("a client Mac is revoked, not severed: there is nothing of grove's on it to gate")
	}
	if len(report.Errors) != 0 {
		t.Errorf("errors: %v", report.Errors)
	}

	// A refused node is told why and how back, not just 401.
	rec := f.do(http.MethodGet, "/api/v1/broker/entries", f.broker, "")
	if rec.Code != http.StatusUnauthorized || !strings.Contains(rec.Body.String(), "grove setup") {
		t.Fatalf("revoked broker: %d %q, want 401 naming grove setup", rec.Code, rec.Body.String())
	}
	// Nothing resumes a severed worker but a new join.
	if rec := f.do(http.MethodPost, "/api/v1/workers/mac-1/resume", "operator-secret", ""); rec.Code != http.StatusConflict {
		t.Fatalf("resume of a severed worker: %d, want 409", rec.Code)
	}
	if len(f.oc.resumeCalls) != 0 {
		t.Fatalf("resumed %v", f.oc.resumeCalls)
	}
	st := f.do(http.MethodGet, "/api/v1/emergency/cutoff", "operator-secret", "")
	if st.Code != http.StatusOK || !strings.Contains(st.Body.String(), `"engaged":true`) || !strings.Contains(st.Body.String(), `"reason":"drill"`) {
		t.Fatalf("status: %d %s", st.Code, st.Body.String())
	}
}

func TestCutoff_ScopeReachesOnlyTheCutoff(t *testing.T) {
	f := newCutoffFixture(t)
	if rec := f.do(http.MethodGet, "/api/v1/emergency/cutoff", f.argos, ""); rec.Code != http.StatusOK {
		t.Fatalf("emergency:cutoff GET: %d", rec.Code)
	}
	for _, path := range []string{"/api/v1/fleet", "/api/v1/jobs", "/api/v1/access/devices", "/api/v1/broker/entries"} {
		if rec := f.do(http.MethodGet, path, f.argos, ""); rec.Code != http.StatusForbidden {
			t.Errorf("emergency:cutoff GET %s: %d, want 403", path, rec.Code)
		}
	}
	// A dispatch or read credential can't pull it.
	if rec := f.do(http.MethodPost, "/api/v1/emergency/cutoff", f.ci, `{"confirm":"CUT OFF"}`); rec.Code != http.StatusForbidden {
		t.Fatalf("dispatch credential POST: %d, want 403", rec.Code)
	}
	report := f.engage(t, f.argos)
	if report.Cutoff.By == "" || !f.cut.Severed("mac-1") {
		t.Fatalf("argos's cutoff not recorded: %+v", report.Cutoff)
	}
	if _, ok := f.access.Authenticate(f.argos); !ok {
		t.Fatal("the credential that pulled the cutoff must survive it, to watch the way back")
	}
}

func TestCutoff_EndsRequestsInFlight(t *testing.T) {
	f := newCutoffFixture(t)
	started, ended := make(chan struct{}), make(chan error, 1)
	// A log stream held open by the worker's own client credential.
	f.ds.logsFunc = func(ctx context.Context, id string, follow bool) (io.ReadCloser, error) {
		pr, pw := io.Pipe()
		go func() {
			close(started)
			<-ctx.Done()
			ended <- ctx.Err()
			pw.CloseWithError(ctx.Err())
		}()
		return pr, nil
	}
	go f.do(http.MethodGet, "/api/v1/jobs/run/logs?follow=true", f.client, "")
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("log stream never started")
	}
	report := f.engage(t, "operator-secret")
	select {
	case <-ended:
	case <-time.After(5 * time.Second):
		t.Fatal("the cutoff left a revoked credential's stream running")
	}
	if report.SeveredRequests < 1 {
		t.Errorf("severedRequests = %d, want at least the log stream", report.SeveredRequests)
	}
}

func TestCutoff_DropsPendingJoins(t *testing.T) {
	f := newCutoffFixture(t)
	if rec := f.do(http.MethodPost, "/api/v1/join/requests", "", `{"name":"intruder","tailnetIp":"192.0.2.1"}`); rec.Code != http.StatusCreated {
		t.Fatalf("create join: %d", rec.Code)
	}
	report := f.engage(t, "operator-secret")
	if report.DroppedJoins != 1 {
		t.Fatalf("dropped %d joins, want 1", report.DroppedJoins)
	}
	if rec := f.do(http.MethodGet, "/api/v1/join/pending", "operator-secret", ""); strings.Contains(rec.Body.String(), "intruder") {
		t.Fatal("a join request from before the cutoff survived it")
	}
}

// The way back: `grove setup` on the Mac, approved on the control plane, and nothing else.
func TestCutoff_RejoinRestoresTheWorker(t *testing.T) {
	f := newCutoffFixture(t)
	f.engage(t, "operator-secret")

	join := func(name string) string {
		t.Helper()
		rec := f.do(http.MethodPost, "/api/v1/join/requests", "", `{"name":"`+name+`","tailnetIp":"192.0.2.1"}`)
		if rec.Code != http.StatusCreated {
			t.Fatalf("create join: %d %s", rec.Code, rec.Body.String())
		}
		var start struct{ Code string }
		_ = json.Unmarshal(rec.Body.Bytes(), &start)
		return start.Code
	}
	// From the machine mac-1's broker was bound to: no --replace needed, the worker comes back.
	code := join("mac-1")
	if rec := f.do(http.MethodPost, "/api/v1/join/approve/"+code, "operator-secret", ""); rec.Code != http.StatusOK {
		t.Fatalf("approve: %d %s", rec.Code, rec.Body.String())
	}
	if f.cut.Severed("mac-1") {
		t.Fatal("mac-1 still severed after its join was approved")
	}
	if !slices.Contains(f.oc.resumeCalls, "mac-1") {
		t.Fatal("a re-enrolled worker paused only by the cutoff should be resumed")
	}
	if e := f.pauses.Get("mac-1"); e.Operator != nil {
		t.Fatalf("cutoff pause reason left behind: %+v", e)
	}
	if !f.cut.Severed("mac-2") || !f.cut.Status().Engaged() {
		t.Fatal("mac-2 was not re-enrolled and must stay cut off")
	}

	// mac-2's broker was bound nowhere we know (no binding): joining under its name from another
	// machine needs --replace, like any existing worker's name.
	f.cut.Engage(time.Now(), "operator", "", []cutoff.Worker{{Name: "mac-2", Bindings: []cutoff.Binding{{IP: "198.51.100.7"}}}})
	code = join("mac-2")
	if rec := f.do(http.MethodPost, "/api/v1/join/approve/"+code, "operator-secret", ""); rec.Code != http.StatusConflict {
		t.Fatalf("join under a severed worker's name from another machine: %d, want 409 (needs --replace)", rec.Code)
	}
	if !f.cut.Severed("mac-2") {
		t.Fatal("a refused join must not restore the worker")
	}
}

type fakeCloudNodes struct {
	names   []string
	severed int
}

func (f *fakeCloudNodes) Sever(time.Time) ([]string, error) {
	f.severed++
	return f.names, nil
}

// A cloud node's tunnel is closed and its Nomad node drained, found by its name or by its meta.
func TestCutoff_SeversCloudNodes(t *testing.T) {
	f := newCutoffFixture(t)
	cloud := &fakeCloudNodes{names: []string{"hetzner-1"}}
	f.srv.opts.CloudNodes = cloud
	f.nc.nodes = append(f.nc.nodes,
		nomad.Node{ID: "c1", Name: "hetzner-1"},
		nomad.Node{ID: "c2", Name: "forgotten", Meta: map[string]string{CloudNodeMeta: "true"}},
	)
	report := f.engage(t, "operator-secret")
	if cloud.severed != 1 {
		t.Fatalf("Sever called %d times, want 1", cloud.severed)
	}
	if !slices.Equal(report.SeveredCloudNodes, []string{"hetzner-1"}) {
		t.Errorf("severed cloud nodes = %v", report.SeveredCloudNodes)
	}
	for _, want := range []string{"hetzner-1", "forgotten"} {
		if !slices.Contains(report.DrainedNodes, want) {
			t.Errorf("cloud node %s not drained: %v", want, report.DrainedNodes)
		}
	}
	if slices.Contains(report.DrainedNodes, "control-plane") {
		t.Error("drained the control plane's own client")
	}
}

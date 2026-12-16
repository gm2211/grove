package server

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gm2211/grove/internal/artifacts"
	"github.com/gm2211/grove/internal/dispatch"
	"github.com/gm2211/grove/internal/joboutput"
)

func TestPostJobs_DispatchesAndReturnsID(t *testing.T) {
	ds := &fakeDispatch{
		jobs:      map[string]*dispatch.Job{},
		submitJob: &dispatch.Job{ID: "abc123", Status: dispatch.StatusPending},
	}
	srv := newTestServer(nil, nil, ds, Options{InsecureNoAuth: true})

	body := `{"kind":"shell","pool":"linux","script":"echo hi"}`
	req := httptest.NewRequest(http.MethodPost, "/api/v1/jobs", strings.NewReader(body))
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)

	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}
	var out struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out.ID != "abc123" {
		t.Errorf("id = %q, want abc123", out.ID)
	}

	if len(ds.submitCalls) != 1 {
		t.Fatalf("expected 1 submit call, got %d", len(ds.submitCalls))
	}
	if ds.submitCalls[0].Kind != dispatch.KindShell || ds.submitCalls[0].Pool != "linux" {
		t.Errorf("submit call = %+v", ds.submitCalls[0])
	}
}

func TestEnrolledDeviceDispatchIsLimitedToBuildAndAgentWithoutSecrets(t *testing.T) {
	store, err := NewAccessStore(t.TempDir() + "/devices.json")
	if err != nil {
		t.Fatal(err)
	}
	token, _, err := store.Issue("laptop", []string{ScopeRead, ScopeBuild, ScopeAgent})
	if err != nil {
		t.Fatal(err)
	}
	ds := &fakeDispatch{jobs: map[string]*dispatch.Job{}}
	srv := newTestServer(nil, nil, ds, Options{Token: "operator", AccessStore: store})

	submit := func(body string) int {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/jobs", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec.Code
	}
	if got := submit(`{"kind":"shell","pool":"linux","script":"id"}`); got != http.StatusForbidden {
		t.Fatalf("shell status=%d want 403", got)
	}
	if got := submit(`{"kind":"build","pool":"linux","script":"make test","secrets":["deploy-key"]}`); got != http.StatusForbidden {
		t.Fatalf("secret build status=%d want 403", got)
	}
	if got := submit(`{"kind":"build","pool":"linux","script":"make test"}`); got != http.StatusCreated {
		t.Fatalf("build status=%d want 201", got)
	}
	if got := submit(`{"kind":"agent","pool":"linux","script":"codex exec task"}`); got != http.StatusCreated {
		t.Fatalf("agent status=%d want 201", got)
	}
}

func TestPostJobs_IdempotentReplayReturns200(t *testing.T) {
	notCreated := false
	ds := &fakeDispatch{
		jobs:      map[string]*dispatch.Job{},
		submitJob: &dispatch.Job{ID: "abc123", Status: dispatch.StatusRunning},
		created:   &notCreated,
	}
	srv := newTestServer(nil, nil, ds, Options{InsecureNoAuth: true})

	body := `{"kind":"shell","pool":"linux","script":"echo hi","idempotencyKey":"orch:t1:r1"}`
	req := httptest.NewRequest(http.MethodPost, "/api/v1/jobs", strings.NewReader(body))
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200, body=%s", rec.Code, rec.Body.String())
	}
	var out struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out.ID != "abc123" {
		t.Errorf("id = %q, want abc123", out.ID)
	}
}

func TestPostJobs_InvalidJSON(t *testing.T) {
	ds := &fakeDispatch{jobs: map[string]*dispatch.Job{}}
	srv := newTestServer(nil, nil, ds, Options{InsecureNoAuth: true})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/jobs", strings.NewReader("not json"))
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
}

func TestPostJobs_SubmitValidationErrorIs400(t *testing.T) {
	ds := &fakeDispatch{jobs: map[string]*dispatch.Job{}, submitErr: dispatch.ErrNotFound}
	srv := newTestServer(nil, nil, ds, Options{InsecureNoAuth: true})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/jobs", strings.NewReader(`{"kind":"shell","pool":"linux","script":"x"}`))
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
}

// TestPostJobs_EnvironmentIsDecodedAndRefusalIs400: the wire form of JobRequest.Environment reaches
// dispatch, and its refusal (an image no pool allows, an unpinned tag) comes back as a 400.
func TestPostJobs_EnvironmentIsDecodedAndRefusalIs400(t *testing.T) {
	refusal := dispatch.ValidateEnvironmentImage("ghcr.io/acme/builder:latest", []string{"ghcr.io/acme/"})
	if refusal == nil {
		t.Fatal("a tag must be refused")
	}
	ds := &fakeDispatch{jobs: map[string]*dispatch.Job{}, submitErr: refusal}
	srv := newTestServer(nil, nil, ds, Options{InsecureNoAuth: true})
	body := `{"kind":"build","pool":"linux","repo":"https://github.com/x/y","script":"x","environment":{"image":"ghcr.io/acme/builder:latest"}}`
	req := httptest.NewRequest(http.MethodPost, "/api/v1/jobs", strings.NewReader(body))
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400, body=%s", rec.Code, rec.Body.String())
	}
	if len(ds.submitCalls) != 1 || ds.submitCalls[0].Environment == nil || ds.submitCalls[0].Environment.Image != "ghcr.io/acme/builder:latest" {
		t.Fatalf("environment did not reach dispatch: %+v", ds.submitCalls)
	}
}

// TestPostJobs_ToolchainIsDecodedAndRefusalIs400: the wire form of Environment.Toolchain reaches
// dispatch, its refusal is a 400, and an unknown tool never reaches dispatch at all.
func TestPostJobs_ToolchainIsDecodedAndRefusalIs400(t *testing.T) {
	refusal := dispatch.ValidateToolchain(&dispatch.Toolchain{Node: &dispatch.ToolVersion{Version: "22"}})
	if refusal == nil {
		t.Fatal("a major-only node version must be refused")
	}
	post := func(srv http.Handler, toolchain string) *httptest.ResponseRecorder {
		body := `{"kind":"build","pool":"macos","repo":"https://github.com/x/y","script":"x","environment":{"toolchain":` + toolchain + `}}`
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/jobs", strings.NewReader(body)))
		return rec
	}
	ds := &fakeDispatch{jobs: map[string]*dispatch.Job{}, submitErr: refusal}
	srv := newTestServer(nil, nil, ds, Options{InsecureNoAuth: true})
	if rec := post(srv, `{"node":{"version":"22"},"rust":{"version":"1.99.1","components":["clippy"]}}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400, body=%s", rec.Code, rec.Body.String())
	}
	if len(ds.submitCalls) != 1 {
		t.Fatalf("submit calls = %d", len(ds.submitCalls))
	}
	tc := ds.submitCalls[0].Environment.Toolchain
	if tc == nil || tc.Node == nil || tc.Node.Version != "22" || tc.Rust == nil || tc.Rust.Components[0] != "clippy" {
		t.Fatalf("toolchain did not reach dispatch: %+v", tc)
	}
	for _, bad := range []string{`{"go":{"version":"1.22.0"}}`, `{"rust":{"version":"1.99.1","channel":"nightly"}}`} {
		if rec := post(srv, bad); rec.Code != http.StatusBadRequest {
			t.Errorf("%s: status = %d, want 400", bad, rec.Code)
		}
	}
	if len(ds.submitCalls) != 1 {
		t.Errorf("a request with an unknown tool reached dispatch")
	}
}

func TestGetJob(t *testing.T) {
	job := &dispatch.Job{ID: "job-1", Status: dispatch.StatusRunning}
	ds := &fakeDispatch{jobs: map[string]*dispatch.Job{"job-1": job}}
	srv := newTestServer(nil, nil, ds, Options{InsecureNoAuth: true})

	req := httptest.NewRequest(http.MethodGet, "/api/v1/jobs/job-1", nil)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}

	var got dispatch.Job
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.ID != "job-1" || got.Status != dispatch.StatusRunning {
		t.Errorf("got = %+v", got)
	}
}

func TestGetJob_NotFound(t *testing.T) {
	ds := &fakeDispatch{jobs: map[string]*dispatch.Job{}}
	srv := newTestServer(nil, nil, ds, Options{InsecureNoAuth: true})
	req := httptest.NewRequest(http.MethodGet, "/api/v1/jobs/nope", nil)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", rec.Code)
	}
}

func TestListJobs(t *testing.T) {
	ds := &fakeDispatch{jobs: map[string]*dispatch.Job{
		"a": {ID: "a", Status: dispatch.StatusPending},
		"b": {ID: "b", Status: dispatch.StatusRunning},
	}}
	srv := newTestServer(nil, nil, ds, Options{InsecureNoAuth: true})
	req := httptest.NewRequest(http.MethodGet, "/api/v1/jobs", nil)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	var got []dispatch.Job
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("len = %d, want 2", len(got))
	}
}

func TestCancelJob(t *testing.T) {
	ds := &fakeDispatch{jobs: map[string]*dispatch.Job{"job-1": {ID: "job-1"}}}
	srv := newTestServer(nil, nil, ds, Options{InsecureNoAuth: true})
	req := httptest.NewRequest(http.MethodDelete, "/api/v1/jobs/job-1", nil)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}
	if len(ds.cancelCalls) != 1 || ds.cancelCalls[0] != "job-1" {
		t.Errorf("cancelCalls = %v", ds.cancelCalls)
	}
}

func TestDispatcherCanCancelOnlyOwnJob(t *testing.T) {
	store, err := NewAccessStore(t.TempDir() + "/devices.json")
	if err != nil {
		t.Fatal(err)
	}
	ownerToken, owner, err := store.Issue("owner", []string{ScopeRead, ScopeDispatch})
	if err != nil {
		t.Fatal(err)
	}
	otherToken, _, err := store.Issue("other", []string{ScopeRead, ScopeDispatch})
	if err != nil {
		t.Fatal(err)
	}
	ds := &fakeDispatch{jobs: map[string]*dispatch.Job{"job-1": {ID: "job-1", Request: dispatch.JobRequest{SubmittedBy: owner.ID}}}}
	srv := newTestServer(nil, nil, ds, Options{Token: "operator", AccessStore: store})

	cancel := func(token string) int {
		req := httptest.NewRequest(http.MethodDelete, "/api/v1/jobs/job-1", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec.Code
	}
	if got := cancel(otherToken); got != http.StatusForbidden {
		t.Fatalf("other device status=%d want 403", got)
	}
	if got := cancel(ownerToken); got != http.StatusNoContent {
		t.Fatalf("owner status=%d want 204", got)
	}
	if got := cancel("operator"); got != http.StatusNoContent {
		t.Fatalf("operator status=%d want 204", got)
	}
}

func TestCancelJob_PostAlias(t *testing.T) {
	ds := &fakeDispatch{jobs: map[string]*dispatch.Job{"job-1": {ID: "job-1"}}}
	srv := newTestServer(nil, nil, ds, Options{InsecureNoAuth: true})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/jobs/job-1/cancel", nil)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}
	if len(ds.cancelCalls) != 1 || ds.cancelCalls[0] != "job-1" {
		t.Errorf("cancelCalls = %v", ds.cancelCalls)
	}
}

func TestCancelJob_PostAlias_NotFound(t *testing.T) {
	ds := &fakeDispatch{jobs: map[string]*dispatch.Job{}}
	srv := newTestServer(nil, nil, ds, Options{InsecureNoAuth: true})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/jobs/nope/cancel", nil)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", rec.Code)
	}
}

func TestCancelJob_NotFound(t *testing.T) {
	ds := &fakeDispatch{jobs: map[string]*dispatch.Job{}}
	srv := newTestServer(nil, nil, ds, Options{InsecureNoAuth: true})
	req := httptest.NewRequest(http.MethodDelete, "/api/v1/jobs/nope", nil)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", rec.Code)
	}
}

func TestJobLogs_ChunkedByDefault_Denied(t *testing.T) {
	assertOutputDenied(t)
}

func TestJobLogs_SSEWhenRequested_Denied(t *testing.T) {
	assertOutputDenied(t)
}

func TestJobLogs_NotFound_Denied(t *testing.T) {
	assertOutputDenied(t)
}

// Prior stream/lookup behavior is superseded by unconditional output quarantine.
func TestJobLogs_NoAllocationYet_NonFollow_Returns200Pending_Denied(t *testing.T) {
	assertOutputDenied(t)
}

// Prior stream/lookup behavior is superseded by unconditional output quarantine.
func TestJobLogs_NoAllocationYet_NDJSON_Returns200Pending_Denied(t *testing.T) {
	assertOutputDenied(t)
}

// Prior stream/lookup behavior is superseded by unconditional output quarantine.
func TestJobLogs_Follow_BoundsContextWithWaitDeadline_Denied(t *testing.T) {
	assertOutputDenied(t)
}

// Prior stream/lookup behavior is superseded by unconditional output quarantine.
func TestJobLogs_NoFollow_ContextHasNoDeadline_Denied(t *testing.T) {
	assertOutputDenied(t)
}

func linesChanOf(lines ...dispatch.LogLine) <-chan dispatch.LogLine {
	ch := make(chan dispatch.LogLine, len(lines))
	for _, ln := range lines {
		ch <- ln
	}
	close(ch)
	return ch
}

func TestJobLogs_NDJSON_Denied(t *testing.T) {
	assertOutputDenied(t)
}

func TestJobLogs_NDJSON_SinceOffsetSkipsEarlierLines_Denied(t *testing.T) {
	assertOutputDenied(t)
}

func TestGetArtifact_StreamsFromArtifactStore_Denied(t *testing.T) {
	assertOutputDenied(t)
}

// Prior stream/lookup behavior is superseded by unconditional output quarantine.
func TestGetArtifact_FromFSStore_Denied(t *testing.T) {
	assertOutputDenied(t)
}

func TestGetArtifact_NotFound_Denied(t *testing.T) {
	assertOutputDenied(t)
}

func TestGetArtifact_NilClientYields404_Denied(t *testing.T) {
	assertOutputDenied(t)
}

// jobReadFixture is a server with an access store, one job submitted by "owner" (carrying env
// values) and one by another device, plus an artifact under each. Tokens: operator, owner, other.
func jobReadFixture(t *testing.T) (srv *Server, ownerToken, otherToken string) {
	t.Helper()
	store, err := NewAccessStore(t.TempDir() + "/devices.json")
	if err != nil {
		t.Fatal(err)
	}
	ownerToken, owner, err := store.Issue("owner", []string{ScopeRead, ScopeBuild})
	if err != nil {
		t.Fatal(err)
	}
	otherToken, other, err := store.Issue("other", []string{ScopeRead, ScopeBuild})
	if err != nil {
		t.Fatal(err)
	}
	ds := &fakeDispatch{jobs: map[string]*dispatch.Job{
		"job-1": {ID: "job-1", Request: dispatch.JobRequest{SubmittedBy: owner.ID, Env: map[string]string{"API_KEY": "s3cret"}}},
		"job-2": {ID: "job-2", Request: dispatch.JobRequest{SubmittedBy: other.ID}},
	}}
	obj := func(key string) struct {
		data []byte
		obj  artifacts.Object
	} {
		return struct {
			data []byte
			obj  artifacts.Object
		}{data: []byte("x"), obj: artifacts.Object{Path: key, Size: 1, ContentType: "text/html"}}
	}
	fa := &fakeArtifactsClient{objects: map[string]struct {
		data []byte
		obj  artifacts.Object
	}{
		"jobs/job-1/out.html": obj("jobs/job-1/out.html"),
		"jobs/job-2/out.html": obj("jobs/job-2/out.html"),
	}}
	return New(&fakeOrchard{}, &fakeNomad{}, ds, fa, Options{Token: "operator", AccessStore: store}), ownerToken, otherToken
}

func getAs(srv *Server, token, path string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	return rec
}

func TestJobReads_EnvValuesAreRedactedEvenForOperatorAndOwner(t *testing.T) {
	srv, ownerToken, _ := jobReadFixture(t)
	for _, token := range []string{"operator", ownerToken} {
		rec := getAs(srv, token, "/api/v1/jobs/job-1")
		if rec.Code != http.StatusOK {
			t.Fatalf("get status=%d body=%s", rec.Code, rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), "s3cret") {
			t.Fatalf("env value leaked in GET /jobs/job-1: %s", rec.Body.String())
		}
		var got dispatch.Job
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		if got.Request.Env["API_KEY"] != redactedEnvValue {
			t.Errorf("env = %v, want API_KEY kept with a redacted value", got.Request.Env)
		}
		list := getAs(srv, token, "/api/v1/jobs")
		if list.Code != http.StatusOK || strings.Contains(list.Body.String(), "s3cret") {
			t.Fatalf("list status=%d leaked env: %s", list.Code, list.Body.String())
		}
	}
}

func TestJobReads_NonOperatorSeesOnlyOwnJobs(t *testing.T) {
	srv, ownerToken, otherToken := jobReadFixture(t)

	var listed []dispatch.Job
	rec := getAs(srv, ownerToken, "/api/v1/jobs")
	if err := json.Unmarshal(rec.Body.Bytes(), &listed); err != nil {
		t.Fatal(err)
	}
	if len(listed) != 1 || listed[0].ID != "job-1" {
		t.Fatalf("owner list = %+v, want only job-1", listed)
	}
	rec = getAs(srv, "operator", "/api/v1/jobs")
	listed = nil
	if err := json.Unmarshal(rec.Body.Bytes(), &listed); err != nil {
		t.Fatal(err)
	}
	if len(listed) != 2 {
		t.Fatalf("operator list len = %d, want 2", len(listed))
	}

	for _, path := range []string{"/api/v1/jobs/job-1"} {
		if got := getAs(srv, otherToken, path).Code; got != http.StatusForbidden {
			t.Errorf("other device GET %s = %d, want 403", path, got)
		}
		if got := getAs(srv, ownerToken, path).Code; got != http.StatusOK {
			t.Errorf("owner GET %s = %d, want 200", path, got)
		}
		if got := getAs(srv, "operator", path).Code; got != http.StatusOK {
			t.Errorf("operator GET %s = %d, want 200", path, got)
		}
	}
}

func TestGetArtifact_RejectsTraversalAndSetsDownloadHeaders_Denied(t *testing.T) {
	assertOutputDenied(t)
}

func TestSafeArtifactPath(t *testing.T) {
	for p, want := range map[string]bool{
		"out.bin": true, "dir/out.bin": true, "": false, "/abs": false, "..": false,
		"a/../b": false, "./a": false, "a//b": false, `a\..\b`: false, "a/": false,
	} {
		if got := safeArtifactPath(p); got != want {
			t.Errorf("safeArtifactPath(%q) = %v, want %v", p, got, want)
		}
	}
}

func TestDispatchScopeCannotRunShellWithoutShellScope(t *testing.T) {
	store, err := NewAccessStore(t.TempDir() + "/devices.json")
	if err != nil {
		t.Fatal(err)
	}
	dispatchToken, _, err := store.Issue("ci-bot", []string{ScopeRead, ScopeDispatch})
	if err != nil {
		t.Fatal(err)
	}
	shellToken, _, err := store.Issue("shell-box", []string{ScopeShell})
	if err != nil {
		t.Fatal(err)
	}
	ds := &fakeDispatch{jobs: map[string]*dispatch.Job{}}
	srv := newTestServer(nil, nil, ds, Options{Token: "operator", AccessStore: store})
	submit := func(token, kind string) int {
		body := `{"kind":"` + kind + `","pool":"linux","script":"id"}`
		req := httptest.NewRequest(http.MethodPost, "/api/v1/jobs", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec.Code
	}
	for _, tc := range []struct {
		token, kind string
		want        int
	}{
		{dispatchToken, "shell", http.StatusForbidden},
		{dispatchToken, "build", http.StatusCreated},
		{dispatchToken, "agent", http.StatusCreated},
		{shellToken, "shell", http.StatusCreated},
		{shellToken, "build", http.StatusForbidden},
		{"operator", "shell", http.StatusCreated},
	} {
		if got := submit(tc.token, tc.kind); got != tc.want {
			t.Errorf("submit %s with token %.8s… = %d, want %d", tc.kind, tc.token, got, tc.want)
		}
	}
}

func assertOutputDenied(t *testing.T) {
	t.Helper()
	// Nil backends panic if denial ever reaches dispatch or the artifact store.
	srv := newTestServer(nil, nil, nil, Options{InsecureNoAuth: true})
	for _, path := range []string{"/api/v1/jobs/old/logs", "/api/v1/jobs/old/logs?follow=true", "/api/v1/jobs/missing/logs?format=ndjson&sinceOffset=10", "/api/v1/jobs/old/artifacts/secret.txt", "/api/v1/jobs/old/artifacts/%2e%2e/secret"} {
		for _, accept := range []string{"text/plain", "text/event-stream", "application/x-ndjson"} {
			req := httptest.NewRequest(http.MethodGet, path, nil)
			req.Header.Set("Accept", accept)
			rec := httptest.NewRecorder()
			srv.ServeHTTP(rec, req)
			if rec.Code != http.StatusForbidden || strings.TrimSpace(rec.Body.String()) != joboutput.ErrDisabled.Error() {
				t.Fatalf("output route did not fail closed: %d", rec.Code)
			}
		}
	}
}

func TestJobReadErrorCannotLeakBackendOutput(t *testing.T) {
	marker := "synthetic-output-marker"
	ds := &fakeDispatch{getErr: errors.New(marker), listErr: errors.New(marker)}
	srv := newTestServer(nil, nil, ds, Options{InsecureNoAuth: true})
	for _, path := range []string{"/api/v1/jobs/old", "/api/v1/jobs"} {
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusBadGateway || strings.Contains(rec.Body.String(), marker) {
			t.Fatal("backend diagnostic escaped quarantine")
		}
	}
}

package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gm2211/grove/internal/orchard"
)

func TestJoinRequiresOperatorApprovalAndDeliversCredentialOnce(t *testing.T) {
	oc := &fakeOrchard{}
	access, err := NewAccessStore(t.TempDir() + "/devices.json")
	if err != nil {
		t.Fatal(err)
	}
	// An earlier `grove setup` run on the same Mac, plus credentials an operator issued.
	_, earlier, err := access.Issue("new-mac", []string{ScopeRead, ScopeDispatch})
	if err != nil {
		t.Fatal(err)
	}
	_, shellSameName, _ := access.Issue("new-mac", []string{ScopeRead, ScopeShell})
	_, otherDevice, _ := access.Issue("ci-bot", []string{ScopeRead, ScopeDispatch})
	active := func(id string) bool {
		for _, c := range access.List() {
			if c.ID == id {
				return c.RevokedAt == nil
			}
		}
		t.Fatalf("credential %s missing", id)
		return false
	}
	srv := newTestServer(oc, nil, nil, Options{Token: "operator-secret", AccessStore: access, ControllerURL: "http://100.64.0.1:6120", ServerURL: "http://100.64.0.1:6130", IssueWorkerBootstrap: func(context.Context, string) (string, error) { return "worker-bootstrap", nil }})
	create := httptest.NewRequest(http.MethodPost, "/api/v1/join/requests", bytes.NewBufferString(`{"name":"new-mac","tailnetIp":"192.0.2.1"}`))
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, create)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create status=%d body=%s", rec.Code, rec.Body.String())
	}
	var start struct{ ID, Secret, Code string }
	if err := json.Unmarshal(rec.Body.Bytes(), &start); err != nil {
		t.Fatal(err)
	}

	poll := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/join/requests/"+start.ID, nil)
		req.Header.Set("X-Grove-Join-Secret", start.Secret)
		out := httptest.NewRecorder()
		srv.ServeHTTP(out, req)
		return out
	}
	pollVerify := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/join/requests/"+start.ID, nil)
		req.Header.Set("X-Grove-Join-Secret", start.Secret)
		req.Header.Set("X-Grove-Join-Phase", "verify")
		out := httptest.NewRecorder()
		srv.ServeHTTP(out, req)
		return out
	}
	if got := poll(); got.Code != http.StatusAccepted {
		t.Fatalf("pending status=%d", got.Code)
	}

	approve := httptest.NewRequest(http.MethodPost, "/api/v1/join/approve/"+start.Code, nil)
	approve.Header.Set("Authorization", "Bearer operator-secret")
	approved := httptest.NewRecorder()
	srv.ServeHTTP(approved, approve)
	if approved.Code != http.StatusOK {
		t.Fatalf("approve status=%d body=%s", approved.Code, approved.Body.String())
	}
	got := poll()
	if got.Code != http.StatusOK {
		t.Fatalf("approved poll status=%d body=%s", got.Code, got.Body.String())
	}
	if !bytes.Contains(got.Body.Bytes(), []byte(`"bootstrapToken":"worker-bootstrap"`)) {
		t.Fatalf("missing bootstrap token: %s", got.Body.String())
	}
	if !bytes.Contains(got.Body.Bytes(), []byte(`"clientToken":`)) || !bytes.Contains(got.Body.Bytes(), []byte(`"deviceId":`)) {
		t.Fatalf("missing device credential: %s", got.Body.String())
	}
	if again := poll(); again.Code != http.StatusOK || !bytes.Contains(again.Body.Bytes(), []byte(`"bootstrapToken":"worker-bootstrap"`)) {
		t.Fatalf("credential delivery was not retryable: %d %s", again.Code, again.Body.String())
	}
	if !active(earlier.ID) {
		t.Fatal("the Mac's earlier credential must stay valid until the new enrollment finishes")
	}
	var delivered struct{ DeviceID, BrokerDeviceID, BrokerToken string }
	_ = json.Unmarshal(got.Body.Bytes(), &delivered)
	if delivered.BrokerToken == "" || delivered.BrokerDeviceID == "" {
		t.Fatalf("missing broker credential: %s", got.Body.String())
	}
	if p, ok := access.Authenticate(delivered.BrokerToken); !ok || p.Name != "new-mac" || len(p.Scopes) != 1 || p.Scopes[0] != ScopeBroker {
		t.Fatalf("broker credential = %+v, want only the broker scope, named after the worker", p)
	}
	oc.workers = []orchard.Worker{{Name: "new-mac", Offline: false, LastSeen: time.Now().Add(time.Second)}}
	if online := pollVerify(); online.Code != http.StatusOK || !bytes.Contains(online.Body.Bytes(), []byte(`"workerOnline":true`)) {
		t.Fatalf("online status=%d %s", online.Code, online.Body.String())
	}
	if active(earlier.ID) {
		t.Error("the Mac's earlier join credential should be revoked once the new one is enrolled")
	}
	if !active(delivered.DeviceID) || !active(delivered.BrokerDeviceID) {
		t.Error("the newly delivered credentials must stay active")
	}
	if !active(shellSameName.ID) || !active(otherDevice.ID) {
		t.Error("operator-issued credentials (shell scope, other names) must never be revoked by a join")
	}
	if gone := poll(); gone.Code != http.StatusNotFound {
		t.Fatalf("completed request retained: %d", gone.Code)
	}
}

func TestJoinRejectsSpoofedTailnetIP(t *testing.T) {
	srv := newTestServer(nil, nil, nil, Options{})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/join/requests", bytes.NewBufferString(`{"name":"fake","tailnetIp":"100.64.0.99"}`))
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status=%d want 403", rec.Code)
	}
}

func TestJoinApprovalRequiresOperatorToken(t *testing.T) {
	srv := newTestServer(nil, nil, nil, Options{Token: "operator-secret"})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/join/approve/ABCDEFGH", nil)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status=%d want 401", rec.Code)
	}
}

func TestPendingJoinsAreOperatorOnlyAndClearOnApproval(t *testing.T) {
	access, err := NewAccessStore(t.TempDir() + "/devices.json")
	if err != nil {
		t.Fatal(err)
	}
	srv := newTestServer(&fakeOrchard{}, nil, nil, Options{Token: "operator-secret", AccessStore: access, ControllerURL: "http://100.64.0.1:6120", ServerURL: "http://100.64.0.1:6130", IssueWorkerBootstrap: func(context.Context, string) (string, error) { return "worker-bootstrap", nil }})

	create := func(name, ip string) string {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/join/requests", bytes.NewBufferString(`{"name":"`+name+`","tailnetIp":"`+ip+`"}`))
		req.RemoteAddr = ip + ":40000"
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusCreated {
			t.Fatalf("create %s status=%d body=%s", name, rec.Code, rec.Body.String())
		}
		var start struct{ Code string }
		if err := json.Unmarshal(rec.Body.Bytes(), &start); err != nil {
			t.Fatal(err)
		}
		return start.Code
	}
	pending := func(token string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/join/pending", nil)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}

	firstCode := create("mac-one", "192.0.2.1")
	create("mac-two", "192.0.2.2")

	// Unauthenticated callers must not be able to read a code: holding one is equivalent to
	// being able to approve the Mac that owns it.
	if got := pending(""); got.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous pending status=%d, want 401", got.Code)
	}
	// Nor may a worker's own device credential, which carries build/agent scope but not operator.
	deviceToken, _, err := access.Issue("mac-one", []string{ScopeRead, ScopeBuild, ScopeAgent})
	if err != nil {
		t.Fatal(err)
	}
	if got := pending(deviceToken); got.Code != http.StatusForbidden {
		t.Fatalf("device pending status=%d, want 403", got.Code)
	}

	listed := func() []pendingJoin {
		rec := pending("operator-secret")
		if rec.Code != http.StatusOK {
			t.Fatalf("operator pending status=%d body=%s", rec.Code, rec.Body.String())
		}
		var out []pendingJoin
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return out
	}

	joins := listed()
	if len(joins) != 2 {
		t.Fatalf("pending=%d, want 2: %+v", len(joins), joins)
	}
	for _, jr := range joins {
		if jr.Name == "" || jr.TailnetIP == "" || jr.Code == "" || jr.ExpiresAt.IsZero() {
			t.Fatalf("pending entry is missing what an operator needs to recognise it: %+v", jr)
		}
	}

	approve := httptest.NewRequest(http.MethodPost, "/api/v1/join/approve/"+firstCode, nil)
	approve.Header.Set("Authorization", "Bearer operator-secret")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, approve)
	if rec.Code != http.StatusOK {
		t.Fatalf("approve status=%d body=%s", rec.Code, rec.Body.String())
	}

	// An approved request is no longer pending — it is now waiting on the Mac itself to pick up
	// its credential, which is not something an operator can act on.
	joins = listed()
	if len(joins) != 1 || joins[0].Name != "mac-two" {
		t.Fatalf("after approval pending=%+v, want only mac-two", joins)
	}
}

func TestDenyJoin(t *testing.T) {
	access, err := NewAccessStore(t.TempDir() + "/devices.json")
	if err != nil {
		t.Fatal(err)
	}
	srv := newTestServer(&fakeOrchard{}, nil, nil, Options{Token: "operator-secret", AccessStore: access, ControllerURL: "http://100.64.0.1:6120", ServerURL: "http://100.64.0.1:6130", IssueWorkerBootstrap: func(context.Context, string) (string, error) { return "worker-bootstrap", nil }})
	type started struct{ ID, Secret, Code string }
	create := func(name, ip string) started {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/join/requests", bytes.NewBufferString(`{"name":"`+name+`","tailnetIp":"`+ip+`"}`))
		req.RemoteAddr = ip + ":40000"
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusCreated {
			t.Fatalf("create %s status=%d body=%s", name, rec.Code, rec.Body.String())
		}
		var s started
		_ = json.Unmarshal(rec.Body.Bytes(), &s)
		return s
	}
	do := func(method, path, token string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, nil)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}
	poll := func(s started) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/join/requests/"+s.ID, nil)
		req.Header.Set("X-Grove-Join-Secret", s.Secret)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}

	victim := create("deny-me", "192.0.2.10")
	other := create("keep-me", "192.0.2.11")
	if n := srv.ActiveJoins(); n != 2 {
		t.Fatalf("ActiveJoins = %d, want 2", n)
	}

	// Not the operator: refused, and the request is untouched.
	if rec := do(http.MethodPost, "/api/v1/join/deny/"+victim.Code, ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("deny without credential = %d, want 401", rec.Code)
	}
	readTok, _, _ := access.Issue("reader", []string{ScopeRead, ScopeDispatch})
	if rec := do(http.MethodPost, "/api/v1/join/deny/"+victim.Code, readTok); rec.Code != http.StatusForbidden {
		t.Fatalf("deny with read+dispatch scope = %d, want 403", rec.Code)
	}
	if rec := poll(victim); rec.Code != http.StatusAccepted {
		t.Fatalf("poll after refused deny = %d, want 202", rec.Code)
	}

	if rec := do(http.MethodPost, "/api/v1/join/deny/NOSUCHCD", "operator-secret"); rec.Code != http.StatusNotFound {
		t.Fatalf("deny unknown code = %d, want 404", rec.Code)
	}
	if rec := do(http.MethodPost, "/api/v1/join/deny/"+strings.ToLower(victim.Code), "operator-secret"); rec.Code != http.StatusOK {
		t.Fatalf("deny = %d %s", rec.Code, rec.Body.String())
	}

	// Gone from the pending list, and no longer holds up a self-update.
	pending := do(http.MethodGet, "/api/v1/join/pending", "operator-secret")
	if strings.Contains(pending.Body.String(), victim.Code) || !strings.Contains(pending.Body.String(), other.Code) {
		t.Fatalf("pending after deny = %s", pending.Body.String())
	}
	if n := srv.ActiveJoins(); n != 1 {
		t.Fatalf("ActiveJoins after deny = %d, want 1", n)
	}
	// The joiner is told, and gets no credential.
	got := poll(victim)
	if got.Code != http.StatusForbidden || !strings.Contains(got.Body.String(), `"status":"denied"`) || strings.Contains(got.Body.String(), "Token") {
		t.Fatalf("poll after deny = %d %s", got.Code, got.Body.String())
	}
	// Approving or denying a denied code finds nothing, and issues nothing.
	if rec := do(http.MethodPost, "/api/v1/join/approve/"+victim.Code, "operator-secret"); rec.Code != http.StatusNotFound {
		t.Fatalf("approve denied = %d, want 404", rec.Code)
	}
	if rec := do(http.MethodPost, "/api/v1/join/deny/"+victim.Code, "operator-secret"); rec.Code != http.StatusNotFound {
		t.Fatalf("deny twice = %d, want 404", rec.Code)
	}
	if n := len(access.List()); n != 1 {
		t.Fatalf("%d credentials exist, want only the 1 issued by this test", n)
	}

	// An approved request can no longer be denied.
	if rec := do(http.MethodPost, "/api/v1/join/approve/"+other.Code, "operator-secret"); rec.Code != http.StatusOK {
		t.Fatalf("approve = %d %s", rec.Code, rec.Body.String())
	}
	if rec := do(http.MethodPost, "/api/v1/join/deny/"+other.Code, "operator-secret"); rec.Code != http.StatusConflict {
		t.Fatalf("deny approved = %d, want 409", rec.Code)
	}
	if rec := poll(other); rec.Code != http.StatusOK {
		t.Fatalf("approved request poll = %d, want 200", rec.Code)
	}

	// Mid-approval is refused too.
	mid := create("mid", "192.0.2.12")
	srv.joins.mu.Lock()
	for _, jr := range srv.joins.byID {
		if jr.Code == mid.Code {
			jr.Approving = true
		}
	}
	srv.joins.mu.Unlock()
	if rec := do(http.MethodPost, "/api/v1/join/deny/"+mid.Code, "operator-secret"); rec.Code != http.StatusConflict {
		t.Fatalf("deny approving = %d, want 409", rec.Code)
	}
}

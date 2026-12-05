package server

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// A joining Mac is told how long it has, in seconds, so it can time the wait on its own clock,
// and while it waits the control plane reports a join a restart would lose (`grove serve` holds
// its self-update for it).
func TestJoinRequestReportsTTLAndCountsAsActive(t *testing.T) {
	access, err := NewAccessStore(t.TempDir() + "/devices.json")
	if err != nil {
		t.Fatal(err)
	}
	srv := newTestServer(&fakeOrchard{}, nil, nil, Options{Token: "operator-secret", AccessStore: access})
	if n := srv.ActiveJoins(); n != 0 {
		t.Fatalf("ActiveJoins before any request = %d, want 0", n)
	}
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/join/requests", bytes.NewBufferString(`{"name":"new-mac","tailnetIp":"192.0.2.1"}`)))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create status=%d body=%s", rec.Code, rec.Body.String())
	}
	var out struct {
		ExpiresIn int       `json:"expiresIn"`
		ExpiresAt time.Time `json:"expiresAt"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out.ExpiresIn != int(joinTTL/time.Second) {
		t.Fatalf("expiresIn = %d, want %d", out.ExpiresIn, int(joinTTL/time.Second))
	}
	if left := time.Until(out.ExpiresAt); left < joinTTL-time.Minute || left > joinTTL {
		t.Fatalf("expiresAt is %v away, want about %v", left, joinTTL)
	}
	if n := srv.ActiveJoins(); n != 1 {
		t.Fatalf("ActiveJoins with one waiting = %d, want 1", n)
	}
	srv.joins.mu.Lock()
	for _, jr := range srv.joins.byID {
		jr.ExpiresAt = time.Now().Add(-time.Second)
	}
	srv.joins.mu.Unlock()
	if n := srv.ActiveJoins(); n != 0 {
		t.Fatalf("ActiveJoins after expiry = %d, want 0", n)
	}
}

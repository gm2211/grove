package server

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/gm2211/grove/internal/privatejob"
)

// TestPrivateTake_OnceToTheOperatorOnly: a private job's key and input leave grove serve's
// memory once, to the operator (the control plane's runner), and never to a dispatch credential.
func TestPrivateTake_OnceToTheOperatorOnly(t *testing.T) {
	store, err := NewAccessStore(t.TempDir() + "/devices.json")
	if err != nil {
		t.Fatal(err)
	}
	device, _, err := store.Issue("argos", []string{ScopeRead, ScopeDispatch})
	if err != nil {
		t.Fatal(err)
	}
	keys := privatejob.NewKeys()
	ticket, key := strings.Repeat("ab", 32), bytes.Repeat([]byte{7}, privatejob.KeySize)
	if err := keys.PutWithInput(ticket, key, "gpj1:AAAA"); err != nil {
		t.Fatal(err)
	}
	srv := newTestServer(nil, nil, nil, Options{Token: "operator", AccessStore: store, PrivateKeys: keys})
	body := `{"ticket":"` + ticket + `"}`

	if rec := do(t, srv, http.MethodPost, "/api/v1/private/take", body, device); rec.Code != http.StatusForbidden {
		t.Fatalf("a dispatch credential took a key: status %d", rec.Code)
	}
	if rec := do(t, srv, http.MethodPost, "/api/v1/private/take", body, ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("no credential: status %d", rec.Code)
	}
	for _, bad := range []string{`{"ticket":"AB"}`, `{"ticket":"` + ticket + `","key":"x"}`, `not json`} {
		if rec := do(t, srv, http.MethodPost, "/api/v1/private/take", bad, "operator"); rec.Code != http.StatusBadRequest {
			t.Fatalf("%s: status %d, want 400", bad, rec.Code)
		}
	}

	rec := do(t, srv, http.MethodPost, "/api/v1/private/take", body, "operator")
	if rec.Code != http.StatusOK {
		t.Fatalf("operator take: status %d %s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("Cache-Control = %q", rec.Header().Get("Cache-Control"))
	}
	var got PrivateTakeResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got.Key, key) || got.Input != "gpj1:AAAA" {
		t.Fatalf("took %x %q", got.Key, got.Input)
	}
	if rec := do(t, srv, http.MethodPost, "/api/v1/private/take", body, "operator"); rec.Code != http.StatusNotFound {
		t.Fatalf("second take: status %d, want 404", rec.Code)
	}
	other := `{"ticket":"` + strings.Repeat("cd", 32) + `"}`
	if rec := do(t, srv, http.MethodPost, "/api/v1/private/take", other, "operator"); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown ticket: status %d, want 404", rec.Code)
	}
}

func TestPrivateTake_OffWithoutAStore(t *testing.T) {
	srv := newTestServer(nil, nil, nil, Options{Token: "operator"})
	rec := do(t, srv, http.MethodPost, "/api/v1/private/take", `{"ticket":"`+strings.Repeat("ab", 32)+`"}`, "operator")
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status %d", rec.Code)
	}
}

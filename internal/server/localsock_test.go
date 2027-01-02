package server

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestLocalSocketNeedsAToken(t *testing.T) {
	srv, _ := tailscaleServer(t, nil)
	local := func(token string) int {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/whoami", nil)
		req.Host = "grove"
		req.RemoteAddr = argosPeer // even an address Tailscale would accept counts for nothing here
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		req = req.WithContext(LocalConnContext(req.Context(), nil))
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec.Code
	}
	if code := local(""); code != http.StatusUnauthorized {
		t.Fatalf("local socket without a token: %d, want 401", code)
	}
	if code := local("operator"); code != http.StatusOK {
		t.Fatalf("local socket with a token: %d, want 200", code)
	}
}

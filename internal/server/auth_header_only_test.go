package server

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// The operator token authenticates only in the Authorization header. A token in the URL would land
// in proxy and access logs and browser history, so the server never reads one there, under any of
// the names a client might try; the UI's ESLint rule (ui/eslint.config.js) keeps its requests on
// the one client that sends the header.
func TestAuth_TokenInTheURLIsNeverAccepted(t *testing.T) {
	srv := newTestServer(nil, nil, &fakeDispatch{}, Options{Token: "operator"})
	for _, query := range []string{"token=operator", "access_token=operator", "auth=operator", "bearer=operator"} {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/whoami?"+query, nil)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("GET /api/v1/whoami?%s without a header: status %d, want 401", query, rec.Code)
		}
	}
	req := httptest.NewRequest(http.MethodGet, "/api/v1/whoami", nil)
	req.Header.Set("Authorization", "Bearer operator")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/whoami with the header: status %d, want 200 (body %s)", rec.Code, rec.Body.String())
	}
}

package cli

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/gm2211/grove/internal/dispatch"
)

// submitted runs `grove dispatch args...` against a fake control plane and returns what it sent.
func submitted(t *testing.T, args ...string) dispatch.JobRequest {
	t.Helper()
	var got dispatch.JobRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			t.Errorf("request body: %v", err)
		}
		_, _ = w.Write([]byte(`{"id":"j1"}`))
	}))
	defer srv.Close()
	cfg := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(cfg, []byte("server:\n  url: "+srv.URL+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GROVE_CONFIG", cfg)
	t.Setenv("GROVE_TOKEN", "test")
	Root.SetArgs(append([]string{"dispatch"}, args...))
	defer Root.SetArgs(nil)
	if err := Root.Execute(); err != nil {
		t.Fatal(err)
	}
	return got
}

// The CLI only names the image; the control plane decides whether the pool allows it (S11).
func TestDispatchAsksForAJobImage(t *testing.T) {
	base := []string{"--pool", "linux", "--kind", "build", "--repo", "https://github.com/acme/widget", "--ref", "main"}
	if got := submitted(t, append(base, "--image", "", "--", "make")...); got.Environment != nil {
		t.Fatalf("no --image asked for %+v", got.Environment)
	}
	got := submitted(t, append(base, "--image", "ghcr.io/acme/ci:v3", "--", "make", "test")...)
	if got.Environment == nil || got.Environment.Image != "ghcr.io/acme/ci:v3" || got.Script != "make test" {
		t.Fatalf("sent %+v (environment %+v)", got, got.Environment)
	}
}

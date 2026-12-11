package registryauth

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// fakeGHCR answers like ghcr.io: a 401 bearer challenge on the manifest, anonymous tokens only for
// public repositories, and the manifest for a known tag.
func fakeGHCR(t *testing.T, public map[string]bool, sawAuth *[]string) *httptest.Server {
	t.Helper()
	var srv *httptest.Server
	srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if h := r.Header.Get("Authorization"); h != "" && sawAuth != nil {
			*sawAuth = append(*sawAuth, r.URL.Path+" "+h)
		}
		switch {
		case r.URL.Path == "/token":
			repo := strings.TrimSuffix(strings.TrimPrefix(r.URL.Query().Get("scope"), "repository:"), ":pull")
			if !public[repo] {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_, _ = w.Write([]byte(`{"token":"anon-` + repo + `"}`))
		case strings.HasPrefix(r.URL.Path, "/v2/"):
			rest := strings.TrimPrefix(r.URL.Path, "/v2/")
			repo, ref, _ := strings.Cut(rest, "/manifests/")
			if r.Header.Get("Authorization") != "Bearer anon-"+repo {
				w.Header().Set("WWW-Authenticate", `Bearer realm="https://`+r.Host+`/token",service="ghcr.io",scope="repository:`+repo+`:pull"`)
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			if ref != "latest" && !strings.HasPrefix(ref, "sha256:") {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("Docker-Content-Digest", "sha256:"+strings.Repeat("a", 64))
		default:
			w.WriteHeader(http.StatusTeapot)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestAnonymousPull(t *testing.T) {
	var sawAuth []string
	srv := fakeGHCR(t, map[string]bool{"acme/public": true}, &sawAuth)
	host := strings.TrimPrefix(srv.URL, "https://")
	for image, want := range map[string]PullAccess{
		host + "/acme/public:latest":                            PullPublic,
		host + "/acme/public":                                   PullPublic, // no tag means latest
		host + "/acme/public@sha256:" + strings.Repeat("b", 64): PullPublic,
		host + "/acme/public:nope":                              PullMissing,
		host + "/acme/private:latest":                           PullDenied,
	} {
		got, err := AnonymousPull(context.Background(), srv.Client(), image)
		if got != want || err != nil {
			t.Errorf("%s: got %v, %v; want %v", image, got, err, want)
		}
	}
	for _, a := range sawAuth {
		if !strings.Contains(a, "Bearer anon-") {
			t.Errorf("sent a credential that isn't the anonymous token: %s", a)
		}
	}
}

func TestAnonymousPullRefusesAForeignRealmAndBadNames(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("WWW-Authenticate", `Bearer realm="https://evil.example/token"`)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()
	host := strings.TrimPrefix(srv.URL, "https://")
	if got, err := AnonymousPull(context.Background(), srv.Client(), host+"/acme/x:latest"); got != PullUnknown || err == nil {
		t.Errorf("foreign realm: %v, %v", got, err)
	}
	if got, err := AnonymousPull(context.Background(), nil, "macos-base"); got != PullUnknown || err == nil {
		t.Errorf("local name: %v, %v", got, err)
	}
}

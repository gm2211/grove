package cli

import (
	"bytes"
	"context"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

// A request the browser abandons is not a proxy error: `grove ui` printed
// "http: proxy error: context canceled" for every replaced poll.
func TestUIProxyQuietOnCanceledRequest(t *testing.T) {
	release := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer upstream.Close()
	defer close(release)
	remote, _ := url.Parse(upstream.URL)
	var logs bytes.Buffer
	proxy := uiProxy(remote, "tok", log.New(&logs, "", 0))

	ctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequest(http.MethodGet, "/api/v1/jobs", nil).WithContext(ctx)
	rec := httptest.NewRecorder()
	go func() { time.Sleep(50 * time.Millisecond); cancel() }()
	proxy.ServeHTTP(rec, req)
	if logs.Len() != 0 {
		t.Fatalf("canceled request logged: %q", logs.String())
	}
}

func TestUIProxyLogsRealErrors(t *testing.T) {
	remote, _ := url.Parse("http://127.0.0.1:1") // nothing listens
	var logs bytes.Buffer
	proxy := uiProxy(remote, "tok", log.New(&logs, "", 0))
	rec := httptest.NewRecorder()
	proxy.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/jobs", nil))
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502", rec.Code)
	}
	if !strings.Contains(logs.String(), "/api/v1/jobs") {
		t.Fatalf("real proxy error not logged: %q", logs.String())
	}
}

func TestUIProxySendsDeviceToken(t *testing.T) {
	var got string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Get("Authorization")
	}))
	defer upstream.Close()
	remote, _ := url.Parse(upstream.URL)
	req := httptest.NewRequest(http.MethodGet, "/api/v1/jobs", nil)
	req.Header.Set("Authorization", "Bearer browser")
	uiProxy(remote, "tok", log.New(&bytes.Buffer{}, "", 0)).ServeHTTP(httptest.NewRecorder(), req)
	if got != "Bearer tok" {
		t.Fatalf("Authorization = %q", got)
	}
}

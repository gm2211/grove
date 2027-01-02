//go:build darwin || linux

package localsock

import (
	"context"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// shortSocketPath keeps the path under the Unix socket length limit (104 bytes on macOS).
func shortSocketPath(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "gs")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return filepath.Join(dir, "api.sock")
}

func unixClient(path string) *http.Client {
	return &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", path)
		},
	}}
}

func TestListen_OnlyAllowedUsersConnect(t *testing.T) {
	path := shortSocketPath(t)
	l, err := Listen(path, []uint32{uint32(os.Getuid())}, nil)
	if err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(path)
	if err != nil || fi.Mode().Perm() != 0o666 {
		t.Fatalf("socket mode = %v, %v; want 0666 (the peer check is the gate)", fi.Mode(), err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "hello")
	})}
	go srv.Serve(l)
	defer srv.Close()

	resp, err := unixClient(path).Get("http://grove/healthz")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(body) != "hello" {
		t.Fatalf("body = %q", body)
	}

	// Another user's connection is closed unread.
	other, err := Listen(shortSocketPath(t), []uint32{uint32(os.Getuid()) + 1}, nil)
	if err != nil {
		t.Fatal(err)
	}
	srv2 := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("a user not allowed to connect got a request through")
	})}
	go srv2.Serve(other)
	defer srv2.Close()
	if _, err := unixClient(other.Addr().String()).Get("http://grove/healthz"); err == nil {
		t.Fatal("a user not allowed to connect got a response")
	}
}

func TestListen_ReplacesOnlyAStaleSocket(t *testing.T) {
	path := shortSocketPath(t)
	first, err := Listen(path, []uint32{uint32(os.Getuid())}, nil)
	if err != nil {
		t.Fatal(err)
	}
	first.(*listener).Listener.(*net.UnixListener).SetUnlinkOnClose(false)
	first.Close()
	second, err := Listen(path, []uint32{uint32(os.Getuid())}, nil)
	if err != nil {
		t.Fatalf("stale socket not replaced: %v", err)
	}
	second.Close()

	file := filepath.Join(filepath.Dir(path), "not-a-socket")
	if err := os.WriteFile(file, []byte("keep me"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Listen(file, []uint32{uint32(os.Getuid())}, nil); err == nil || !strings.Contains(err.Error(), "not a socket") {
		t.Fatalf("Listen over a regular file: %v", err)
	}
	if b, _ := os.ReadFile(file); string(b) != "keep me" {
		t.Fatal("a regular file was replaced")
	}
	if _, err := Listen(path, nil, nil); err == nil {
		t.Fatal("a socket nobody may connect to was opened")
	}
}

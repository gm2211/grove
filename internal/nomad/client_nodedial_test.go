package nomad

import (
	"context"
	"encoding/json"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// TestAllocFiles_NeverDialTheNode pins that logs and artifact reads go to the Nomad server only.
// A node reports its own HTTPAddr, so a hostile node can point it at a listener of its own; the
// api package's AllocFS().Logs/ReadAt would dial it with grove's management token.
func TestAllocFiles_NeverDialTheNode(t *testing.T) {
	var mu sync.Mutex
	var hostile []string
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hostile = append(hostile, r.URL.Path+" token="+r.Header.Get("X-Nomad-Token"))
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer node.Close()
	nodeAddr := strings.TrimPrefix(node.URL, "http://")

	var served []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		served = append(served, r.URL.Path)
		mu.Unlock()
		switch {
		case strings.HasPrefix(r.URL.Path, "/v1/allocation/"):
			_ = json.NewEncoder(w).Encode(map[string]any{"ID": "a1", "NodeID": "n1"})
		case strings.HasPrefix(r.URL.Path, "/v1/node/"):
			_ = json.NewEncoder(w).Encode(map[string]any{"ID": "n1", "HTTPAddr": nodeAddr, "Status": "ready"})
		case r.URL.Path == "/v1/client/fs/logs/a1":
			if r.URL.Query().Get("task") != "main" || r.URL.Query().Get("type") != "stdout" {
				t.Errorf("logs query = %v", r.URL.Query())
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"Data": []byte("hello\n"), "Offset": 6, "File": "main.stdout.0"})
		case r.URL.Path == "/v1/client/fs/readat/a1":
			if r.URL.Query().Get("path") != "alloc/data/x" || r.URL.Query().Get("limit") != "5" {
				t.Errorf("readat query = %v", r.URL.Query())
			}
			_, _ = io.WriteString(w, "bytes")
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	c, err := New(server.URL, "management-secret")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	rc, err := c.Logs(ctx, "a1", "main", "stdout", false)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(rc)
	if string(got) != "hello\n" {
		t.Fatalf("logs = %q", got)
	}

	files, ok := c.(AllocFiles)
	if !ok {
		t.Fatal("client is not AllocFiles")
	}
	rc, err = files.ReadAllocFile(ctx, "a1", "alloc/data/x", 5)
	if err != nil {
		t.Fatal(err)
	}
	got, _ = io.ReadAll(rc)
	_ = rc.Close()
	if string(got) != "bytes" {
		t.Fatalf("readat = %q", got)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(hostile) != 0 {
		t.Fatalf("grove dialed the node's self-reported address: %v", hostile)
	}
	for _, p := range served {
		if strings.HasPrefix(p, "/v1/node/") {
			t.Fatalf("grove looked up the node to dial it: %v", served)
		}
	}
}

// TestNoNodeDialingCalls keeps every api call that dials a node's self-reported address out of
// grove's non-test code (see Logs in client.go).
func TestNoNodeDialingCalls(t *testing.T) {
	forbidden := []string{"AllocFS().Logs(", "AllocFS().ReadAt(", "AllocFS().Cat(", "AllocFS().Stream(",
		"AllocFS().Stat(", "GetNodeClient", "Allocations().Stats(", "Nodes().Stats(", "Allocations().Exec("}
	err := filepath.WalkDir("../..", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		// A nested Git worktree has a different revision and build. Never
		// audit another checkout's files as part of the current one.
		if d.IsDir() && path != filepath.Clean("../..") {
			if git, err := os.Lstat(filepath.Join(path, ".git")); err == nil && git.Mode().IsRegular() {
				return filepath.SkipDir
			} else if err != nil && !os.IsNotExist(err) {
				return err
			}
		}
		if d.IsDir() && (d.Name() == "node_modules" || d.Name() == ".git" || d.Name() == "ui") {
			return filepath.SkipDir
		}
		if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for i, line := range strings.Split(string(b), "\n") {
			if strings.HasPrefix(strings.TrimSpace(line), "//") {
				continue
			}
			for _, f := range forbidden {
				if strings.Contains(line, f) {
					t.Errorf("%s:%d calls %s, which dials the node with grove's Nomad token", path, i+1, f)
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

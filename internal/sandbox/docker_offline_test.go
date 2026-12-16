//go:build unix

package sandbox

import (
	"archive/tar"
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// This opt-in runtime test needs only a local Docker socket. No registry,
// external targets, credentials, host mounts or Grove worker are involved.
func TestDockerOfflineRuntime(t *testing.T) {
	if os.Getenv("GROVE_OFFLINE_DOCKER_TEST") != "1" {
		t.Skip("requires local Docker")
	}
	docker := func(input []byte, args ...string) string {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, "docker", append([]string{"--host", "unix:///var/run/docker.sock"}, args...)...)
		cmd.Stdin = bytes.NewReader(input)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("local docker %s: %v: %s", args[0], err, stderr.String())
		}
		if args[0] == "logs" && stderr.Len() != 0 {
			t.Logf("fixture diagnostics: %.300s", stderr.String())
		}
		return strings.TrimSpace(string(out))
	}
	arch := docker(nil, "version", "--format", "{{.Server.Arch}}")
	if arch != "arm64" && arch != "amd64" {
		t.Fatalf("unsupported Docker architecture %q", arch)
	}
	path := filepath.Join(t.TempDir(), "check")
	build := exec.Command("go", "build", "-trimpath", "-o", path, "./testdata/offline")
	build.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux", "GOARCH="+arch)
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build fixture: %v: %s", err, out)
	}
	bin, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var image bytes.Buffer
	w := tar.NewWriter(&image)
	if err := w.WriteHeader(&tar.Header{Name: "check", Mode: 0555, Size: int64(len(bin))}); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(bin); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	id := docker(image.Bytes(), "import", "-")
	if !strings.HasPrefix(id, "sha256:") {
		t.Fatal("no fixture image ID")
	}
	t.Cleanup(func() { docker(nil, "image", "rm", id) })
	var namespaces []string
	var ids []string
	for i := range 2 {
		alloc := fmt.Sprintf("test-%d-%d", os.Getpid(), i)
		j := &job{name: "grove-" + alloc, req: Request{Kind: KindShell, Pool: "linux", AllocID: alloc, Image: id, CPU: 1000, Memory: 128}}
		args := dockerCreateArgs(j)
		// Only substitute the fixture binary for bash. The runtime flags are
		// the exact ones used by Grove when it creates a Linux job.
		args[slices.Index(args, "--entrypoint")+1] = "/check"
		cid := docker(nil, args[1:]...)
		t.Cleanup(func() { docker(nil, "rm", "-f", cid) })
		if got := docker(nil, "inspect", "--format", "{{.HostConfig.NetworkMode}} {{len .Mounts}}", cid); got != "none 0" {
			t.Fatalf("unexpected settings %s", got)
		}
		docker(nil, "start", cid)
		deadline := time.Now().Add(15 * time.Second)
		var log string
		for time.Now().Before(deadline) {
			log = docker(nil, "logs", cid)
			if strings.HasPrefix(log, "offline net:[") {
				break
			}
			if docker(nil, "inspect", "--format", "{{.State.Running}}", cid) != "true" {
				t.Fatalf("network fixture failed: %.600s", log)
			}
			time.Sleep(100 * time.Millisecond)
		}
		if !strings.HasPrefix(log, "offline net:[") || slices.Contains(namespaces, log) {
			t.Fatal("no unique isolated network namespace")
		}
		namespaces = append(namespaces, log)
		ids = append(ids, cid)
	}
	for _, cid := range ids {
		if docker(nil, "inspect", "--format", "{{.State.Running}} {{.HostConfig.NetworkMode}} {{len .Mounts}}", cid) != "true none 0" {
			t.Fatal("fixture not concurrently running without a network and mounts")
		}
	}
	t.Log("two concurrent jobs, distinct loopback-only namespaces, no routes to six IPv4/IPv6 fixture addresses per job, no mounts, no effective capabilities, no-new-privileges")
}

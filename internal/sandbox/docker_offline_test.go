//go:build unix

package sandbox

import (
	"archive/tar"
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/netip"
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
	checkOfflineJobs(t, [2]string{})
}

// A live host control and both test jobs bind the same loopback address at the
// same time. Each observer must see its own marker, even with all three up.
// Distinct boot IDs are required when crossing two disposable Tart guests.
func checkOfflineJobs(t *testing.T, guests [2]string) {
	t.Helper()
	host, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { host.Close() })
	address := host.Addr().String()
	go func() {
		for {
			conn, err := host.Accept()
			if err != nil {
				return
			}
			io.WriteString(conn, "host")
			conn.Close()
		}
	}()
	var local []string
	tailnet4 := netip.MustParsePrefix("100.64.0.0/10")
	tailnet6 := netip.MustParsePrefix("fd7a:115c:a1e0::/48")
	var hasV4, hasV6 bool
	if guests[0] != "" {
		// Only ask the guest kernel for routes to this Mac's own interface
		// addresses. No datagrams, DNS lookups or peer enumeration.
		addrs, err := net.InterfaceAddrs()
		if err != nil {
			t.Fatal(err)
		}
		for _, addr := range addrs {
			p, err := netip.ParsePrefix(addr.String())
			if err == nil && p.Addr().IsGlobalUnicast() {
				local = append(local, p.Addr().String())
				hasV4 = hasV4 || tailnet4.Contains(p.Addr())
				hasV6 = hasV6 || tailnet6.Contains(p.Addr())
			}
		}
	}
	if guests[0] != "" {
		if len(local) == 0 {
			t.Fatal("missing host interface addresses")
		}
		t.Logf("Mac interface addresses in the tailnet ranges included in route checks: IPv4=%t IPv6=%t", hasV4, hasV6)
	}
	type dockerRun func([]byte, ...string) string
	dockerFor := func(guest string) dockerRun {
		return func(input []byte, args ...string) string {
			t.Helper()
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, "docker", append([]string{"--host", "unix:///var/run/docker.sock"}, args...)...)
			if guest != "" {
				cmd = exec.CommandContext(ctx, "tart", append([]string{"exec", "-i", guest, "sudo", "-n", "docker", "--host", "unix:///var/run/docker.sock"}, args...)...)
			}
			cmd.Stdin = bytes.NewReader(input)
			out, err := cmd.Output()
			if err != nil {
				t.Fatalf("fixture docker %s: %v", args[0], err)
			}
			return strings.TrimSpace(string(out))
		}
	}
	arch := dockerFor(guests[0])(nil, "version", "--format", "{{.Server.Arch}}")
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
	images := map[string]string{}
	var ids [2]string
	for i, guest := range guests {
		docker := dockerFor(guest)
		id, ok := images[guest]
		if !ok {
			id = docker(image.Bytes(), "import", "-")
			if !strings.HasPrefix(id, "sha256:") {
				t.Fatal("no fixture image ID")
			}
			images[guest] = id
			t.Cleanup(func() { docker(nil, "image", "rm", id) })
		}
		alloc := fmt.Sprintf("test-%d-%d", os.Getpid(), i)
		j := &job{name: "grove-" + alloc, req: Request{Kind: KindShell, Pool: "linux", AllocID: alloc, Image: id, CPU: 1000, Memory: 128}}
		args := dockerCreateArgs(j)
		// Replace only the entrypoint and its arguments. Keep runtime flags.
		args[slices.Index(args, "--entrypoint")+1] = "/check"
		args = append(args[:len(args)-1], address, fmt.Sprintf("job-%d", i))
		args = append(args, local...)
		cid := docker(nil, args[1:]...)
		ids[i] = cid
		t.Cleanup(func() { docker(nil, "rm", "-f", cid) })
		docker(nil, "start", cid)
	}
	control, err := net.DialTimeout("tcp4", address, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	control.SetReadDeadline(time.Now().Add(2 * time.Second))
	response, err := io.ReadAll(io.LimitReader(control, 16))
	control.Close()
	if err != nil || string(response) != "host" {
		t.Fatal("missing positive host control")
	}
	if family := os.Getenv("GROVE_OFFLINE_TAILNET_CONTROL"); family != "" && guests[0] != "" {
		if family != "4" && family != "6" {
			t.Fatal("GROVE_OFFLINE_TAILNET_CONTROL must be 4 or 6")
		}
		out, err := exec.CommandContext(t.Context(), "tailscale", "ip", "-"+family).Output()
		ip, parseErr := netip.ParseAddr(strings.TrimSpace(string(out)))
		if err != nil || parseErr != nil || !slices.Contains(local, ip.String()) ||
			(family == "4" && !tailnet4.Contains(ip)) || (family == "6" && !tailnet6.Contains(ip)) {
			t.Fatal("missing verified local Tailscale address")
		}
		checkLocalTailnet(t, "tcp"+family, ip, func(addr string) {
			for i, cid := range ids {
				if dockerFor(guests[i])(nil, "exec", cid, "/check", "deny", addr) != "unreachable" {
					t.Fatal("job did not confirm an unreachable endpoint")
				}
			}
		})
		t.Logf("Mac reached its own Tailscale IPv%s listener before and after both jobs reported it unreachable", family)
	}
	var boots, nets [2]string
	for i, cid := range ids {
		docker := dockerFor(guests[i])
		if docker(nil, "inspect", "--format", "{{.State.Running}} {{.HostConfig.NetworkMode}} {{len .Mounts}} {{.HostConfig.LogConfig.Type}}", cid) != "true none 0 none" {
			t.Fatal("job must run without networking, mounts or log collection")
		}
		observation := strings.Fields(docker(nil, "exec", cid, "/check", "observe", address))
		if len(observation) != 3 || observation[0] != fmt.Sprintf("job-%d", i) || !strings.HasPrefix(observation[2], "net:[") {
			t.Fatal("wrong or missing loopback fixture")
		}
		boots[i], nets[i] = observation[1], observation[2]
	}
	if guests[0] != "" && boots[0] == boots[1] {
		t.Fatal("expected separate Linux guests")
	}
	if boots[0] == boots[1] && nets[0] == nets[1] {
		t.Fatal("jobs share a network namespace")
	}
	t.Logf("host and two simultaneous job listeners each returned only their own marker; separate guests=%t; no route to six fixtures and %d local addresses per job; no mounts, logs, effective capabilities or privilege escalation", boots[0] != boots[1], len(local))
}

// checkLocalTailnet uses only a verified address belonging to this Mac. Bind
// an ephemeral port, exchange no data and require a successful local connection
// on both sides of the job checks. Never count a timeout as isolation evidence.
func checkLocalTailnet(t *testing.T, network string, ip netip.Addr, check func(string)) {
	t.Helper()
	l, err := net.ListenTCP(network, net.TCPAddrFromAddrPort(netip.AddrPortFrom(ip, 0)))
	if err != nil {
		t.Fatal("cannot start local tailnet control")
	}
	defer l.Close()
	positive := func() {
		t.Helper()
		c, err := net.DialTimeout(network, l.Addr().String(), 3*time.Second)
		if err != nil {
			t.Fatal("tailnet self-connection failed, test inconclusive")
		}
		defer c.Close()
		if err := l.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
			t.Fatal(err)
		}
		peer, err := l.AcceptTCP()
		if err != nil {
			t.Fatal("tailnet positive control missing")
		}
		defer peer.Close()
		if peer.RemoteAddr().String() != c.LocalAddr().String() {
			t.Fatal("unexpected connection to tailnet control")
		}
	}
	positive()
	check(l.Addr().String())
	positive()
}

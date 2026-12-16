package sandbox

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/gm2211/grove/internal/fleet"
)

// TestTartOfflineRuntime exercises the Linux job boundary on fresh Tart VMs,
// never a registered worker. Each NIC terminates on a separate socket.
// No host shares or bridging. This does not test the scheduler or Softnet.
func TestTartOfflineRuntime(t *testing.T) {
	image := cachedWorkerImage(t, "GROVE_OFFLINE_TART_IMAGE", "linux")
	var guests [2]string
	for i := range guests {
		guests[i] = bootOfflineFixture(t, image)
	}
	for i, name := range guests {
		ready := false
		deadline := time.Now().Add(3 * time.Minute)
		for time.Now().Before(deadline) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			err := exec.CommandContext(ctx, "tart", "exec", name, "sudo", "-n", "docker", "--host", "unix:///var/run/docker.sock", "version", "--format", "{{.Server.Arch}}").Run()
			cancel()
			if err == nil {
				ready = true
				break
			}
			time.Sleep(2 * time.Second)
		}
		if !ready {
			t.Fatal("guest agent or Docker unavailable in disposable VM")
		}
		verifyGuestStartup(t, name)
		t.Logf("disconnected Linux VM %d passed guest readiness before and after Docker restart", i+1)
	}
	checkOfflineJobs(t, guests)
}

// This runs only in a disposable, disconnected Linux clone. Use Grove's actual
// rendered startup script and readiness parser. No rule is installed on the Mac.
func verifyGuestStartup(t *testing.T, name string) {
	t.Helper()
	run := func(phase, script string) string {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, "tart", "exec", "-i", name, "sudo", "-n", "/usr/bin/env", "-i", "/bin/bash", "--noprofile", "--norc", "-s")
		cmd.Stdin = strings.NewReader(script)
		output := guestReply{limit: 256 << 10}
		cmd.Stdout = &output
		if err := cmd.Run(); err != nil {
			t.Fatalf("Linux fixture %s: %v", phase, err)
		}
		return output.String()
	}
	run("startup", fleet.BuildStartupScript(fleet.Pool{Name: "linux", Network: fleet.NetworkIsolated}, "fixture", name, ""))
	for _, phase := range []string{"initial policy", "restart policy"} {
		if phase == "restart policy" {
			run("Docker restart", "/usr/bin/systemctl restart docker.service\n")
		}
		if !readyOutput(OSLinux, run(phase, linuxReadinessScript)) {
			t.Fatalf("guest refused by %s", phase)
		}
	}
}

func bootOfflineFixture(t *testing.T, image string) string {
	t.Helper()
	name := "grove-acceptance-" + rand.Text()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	if err := exec.CommandContext(ctx, "tart", "clone", image, name).Run(); err != nil {
		t.Fatalf("clone test VM: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := exec.CommandContext(ctx, "tart", "delete", name).Run(); err != nil {
			t.Errorf("remove test VM %s: %v", name, err)
		}
	})
	pair, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_DGRAM, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, fd := range pair {
		unix.CloseOnExec(fd)
	}
	if err := unix.SetNonblock(pair[1], true); err != nil {
		unix.Close(pair[0])
		unix.Close(pair[1])
		t.Fatal(err)
	}
	nic := os.NewFile(uintptr(pair[0]), "fixture-nic")
	sink := os.NewFile(uintptr(pair[1]), "fixture-sink")
	t.Cleanup(func() { sink.Close() })
	// Drain and discard frames. The socket never forwards packets.
	go func() {
		buf := make([]byte, 65536)
		for {
			if _, err := sink.Read(buf); err != nil {
				return
			}
		}
	}()
	cmd := exec.Command("tart", "run", "--net-fd=3", "--no-graphics", "--no-audio", "--no-clipboard", "--no-usb-accessories", name)
	cmd.ExtraFiles = []*os.File{nic}
	err = cmd.Start()
	nic.Close()
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { cmd.Wait(); close(done) }()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		_ = exec.CommandContext(ctx, "tart", "stop", name).Run()
		select {
		case <-done:
		case <-ctx.Done():
			cmd.Process.Kill()
			<-done
		}
	})
	select {
	case <-done:
		t.Fatal("Tart stopped during startup")
	case <-time.After(2 * time.Second):
	}
	return name
}

func cachedWorkerImage(t *testing.T, key, platform string) string {
	t.Helper()
	image := os.Getenv(key)
	if image == "" {
		t.Skip("requires a cached Grove image by digest")
	}
	if !regexp.MustCompile("^ghcr[.]io/gm2211/grove-" + platform + "-worker@sha256:[0-9a-f]{64}$").MatchString(image) {
		t.Fatal("requires a pinned Grove worker image")
	}
	type entry struct{ Name string }
	var cached []entry
	data, err := exec.CommandContext(t.Context(), "tart", "list", "--source", "oci", "--format", "json").Output()
	if err != nil || json.Unmarshal(data, &cached) != nil || !slices.ContainsFunc(cached, func(x entry) bool { return x.Name == image }) {
		t.Fatal("image not found in local Tart cache")
	}
	t.Setenv("TART_NO_AUTO_PRUNE", "1")
	return image
}

// Verify the macOS guest PF layer alone on a disposable disconnected clone.
// No job payloads, login/password changes, PAM changes or host PF operations.
func TestTartMacOfflinePF(t *testing.T) {
	image := cachedWorkerImage(t, "GROVE_OFFLINE_MACOS_IMAGE", "macos")
	name := bootOfflineFixture(t, image)
	run := func(script string, limit time.Duration) (string, error) {
		ctx, cancel := context.WithTimeout(t.Context(), limit)
		defer cancel()
		cmd := exec.CommandContext(ctx, "tart", "exec", "-i", name, "sudo", "-n", "/usr/bin/env", "-i", "PATH=/usr/bin:/bin:/usr/sbin:/sbin", "/bin/bash", "--noprofile", "--norc", "-s")
		cmd.Stdin = strings.NewReader(script)
		output := guestReply{limit: 256 << 10}
		cmd.Stdout = &output
		err := cmd.Run()
		return output.String(), err
	}
	deadline := time.Now().Add(4 * time.Minute)
	for {
		out, err := run("/usr/bin/uname -s\n", 6*time.Second)
		if err == nil && strings.TrimSpace(out) == "Darwin" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("macOS guest agent unavailable in disposable clone")
		}
		time.Sleep(3 * time.Second)
	}
	t.Log("macOS guest agent ready")
	startup := fleet.BuildStartupScript(fleet.Pool{Name: "macos", Network: fleet.NetworkIsolated, Password: rand.Text()}, "fixture", name, "")
	// Use the generated job-account preparation and PF install. The separate
	// authorization policy needs its own fully provisioned acceptance image.
	prepare, rest, ok := strings.Cut(startup, "# --- the job user can't become admin ---")
	const pfStart = "# Block all outbound job sockets"
	_, pf, found := strings.Cut(rest, pfStart)
	if !ok || !found || strings.Contains(prepare, "grove:guest-password") {
		t.Fatal("unexpected macOS setup sections")
	}
	if _, err := run(prepare, 90*time.Second); err != nil {
		t.Fatalf("guest account preparation: %v", err)
	}
	if initial, err := run(readinessPrelude+macPFListing, 15*time.Second); err == nil && readyOutput(OSDarwin, initial) {
		t.Fatal("unexpected preinstalled policy")
	}
	// A trusted, data-free local TCP control. The job UID must be able to
	// connect before PF is installed, and only the control user afterwards.
	const socketControl = `set -eu
/usr/bin/nc -lk 127.0.0.1 45891 </dev/null >/dev/null 2>&1 &
listener=$!
trap 'kill "$listener" 2>/dev/null || true' EXIT
sleep 1
kill -0 "$listener"
/usr/bin/nc -G 2 -z 127.0.0.1 45891
[ "$(/usr/bin/sudo -nu _grovejob /usr/bin/id -un)" = "_grovejob" ]
if /usr/bin/sudo -nu _grovejob /usr/bin/nc -G 2 -z 127.0.0.1 45891; then
  echo reachable
else
  [ "$?" = 1 ] || exit 2
  echo denied
fi
/usr/bin/nc -G 2 -z 127.0.0.1 45891
`
	if out, err := run(socketControl, 15*time.Second); err != nil || strings.TrimSpace(out) != "reachable" {
		t.Fatalf("missing positive job-user control before PF: %v", err)
	}
	if _, err := run("set -eu\ngrove_priv() { \"$@\"; }\n"+pfStart+pf, 30*time.Second); err != nil {
		t.Fatalf("macOS PF installation: %v", err)
	}
	listing, err := run(readinessPrelude+macPFListing, 15*time.Second)
	if err != nil {
		t.Fatalf("macOS guest readiness: %v", err)
	}
	for _, line := range strings.Split(listing, "\n") {
		if strings.HasPrefix(line, "anchor ") || strings.HasPrefix(line, "scrub-anchor ") || strings.HasPrefix(line, "block ") || strings.HasPrefix(line, "Status: ") {
			t.Log(line)
		}
	}
	if !readyOutput(OSDarwin, listing) {
		t.Fatal("Grove refused live macOS PF listing")
	}
	if out, err := run(socketControl, 15*time.Second); err != nil || strings.TrimSpace(out) != "denied" {
		t.Fatalf("missing PF denial with a working control listener: %v", err)
	}
	t.Log("local job UID reached the fixture before PF and was denied after, with the privileged control live")
	if _, err := run(fleet.MacOSPAMCheck, 10*time.Second); err != nil {
		if _, err := run(macReadinessScript, 15*time.Second); err == nil {
			t.Fatal("PF alone admitted a VM without PAM lockdown")
		}
		t.Log("worker image lacks PAM lockdown, full admission refused")
	}
}

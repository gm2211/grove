package sandbox

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// TestTartOfflineRuntime exercises the Linux job boundary on fresh Tart VMs,
// never a registered worker. Each NIC terminates on a separate socket.
// No host shares or bridging. This does not test the scheduler or Softnet.
func TestTartOfflineRuntime(t *testing.T) {
	image := os.Getenv("GROVE_OFFLINE_TART_IMAGE")
	if image == "" {
		t.Skip("requires a cached Grove Linux image by digest")
	}
	if !regexp.MustCompile("^ghcr[.]io/gm2211/grove-linux-worker@sha256:[0-9a-f]{64}$").MatchString(image) {
		t.Fatal("requires a pinned Grove Linux worker image")
	}
	type entry struct{ Name string }
	var cached []entry
	data, err := exec.CommandContext(t.Context(), "tart", "list", "--source", "oci", "--format", "json").Output()
	if err != nil || json.Unmarshal(data, &cached) != nil || !slices.ContainsFunc(cached, func(x entry) bool { return x.Name == image }) {
		t.Fatal("image not found in local Tart cache")
	}
	t.Setenv("TART_NO_AUTO_PRUNE", "1")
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
		t.Logf("disconnected Linux VM %d ready", i+1)
	}
	checkOfflineJobs(t, guests)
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

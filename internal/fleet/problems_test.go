package fleet

import (
	"strings"
	"testing"
	"time"

	"github.com/gm2211/grove/internal/nomad"
	"github.com/gm2211/grove/internal/orchard"
)

func TestProblems_NamesEachStuckVMOnceWithItsReason(t *testing.T) {
	now := time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)
	vms := []orchard.VM{
		{Name: "linux-studio-0", Worker: "studio", Status: "running", StartedAt: now.Add(-time.Hour)},
		{Name: "linux-studio-1", Worker: "studio", Status: "running", StartedAt: now.Add(-time.Minute)},
		{Name: "linux-mini-0", Worker: "mini", Status: "running", StartedAt: now.Add(-time.Hour)},
		{Name: "macos-mbp-0", Worker: "mbp", Status: "running", RestartCount: 10, StatusMessage: "VM started, running startup script..."},
		{Name: "macos-mbp-1", Worker: "mbp", Status: "failed", RestartCount: 4, StatusMessage: "VZErrorDomain -9: Failed to get current host key"},
		{Name: "linux-mbp-0", Worker: "mbp", Status: "failed", StatusMessage: "disk full"},
	}
	nodes := []nomad.Node{
		{Name: "linux-studio-0", Status: "ready"},
		{Name: "linux-mini-0", Status: "down"},
	}
	got := Problems(vms, nodes, now)
	want := []struct{ kind, vm string }{
		{ProblemNeedsUnlock, "macos-mbp-1"},
		{ProblemBootLoop, "macos-mbp-0"},
		{ProblemFailed, "linux-mbp-0"},
		{ProblemNotJoined, "linux-mini-0"},
	}
	if len(got) != len(want) {
		t.Fatalf("got %d problems, want %d: %+v", len(got), len(want), got)
	}
	for i, w := range want {
		if got[i].Kind != w.kind || got[i].VM != w.vm {
			t.Errorf("problem %d = %s %s, want %s %s", i, got[i].Kind, got[i].VM, w.kind, w.vm)
		}
		if got[i].Detail == "" || got[i].Worker == "" {
			t.Errorf("problem %d has no detail or worker: %+v", i, got[i])
		}
	}
}

func TestWorkerProblems_OnlyLongOfflineAndNotSnoozed(t *testing.T) {
	now := time.Date(2026, 11, 21, 12, 0, 0, 0, time.UTC)
	workers := []orchard.Worker{
		{Name: "away", Offline: true, LastSeen: now.Add(-WorkerOfflineAfter)},
		{Name: "napping", Offline: true, LastSeen: now.Add(-WorkerOfflineAfter + time.Minute)},
		{Name: "snoozed", Offline: true, LastSeen: now.Add(-72 * time.Hour)},
		{Name: "never-seen", Offline: true},
		{Name: "up", LastSeen: now.Add(-48 * time.Hour)},
	}
	got := WorkerProblems(workers, func(n string) bool { return n == "snoozed" }, now)
	if len(got) != 1 || got[0].Worker != "away" || got[0].Kind != ProblemWorkerOffline || got[0].VM != "" || !got[0].Since.Equal(now.Add(-WorkerOfflineAfter)) {
		t.Fatalf("WorkerProblems = %+v, want only away", got)
	}
	if !strings.Contains(got[0].Detail, "offline for 24h") {
		t.Fatalf("detail = %q", got[0].Detail)
	}
}

func TestHeldProblems_AHeldWorkerStaysListedAndOffersNoSlots(t *testing.T) {
	now := time.Date(2026, 12, 16, 6, 30, 0, 0, time.UTC)
	why := `failed to clone the VM: tart command failed: "": signal: trace/BPT trap`
	missing := []ImageMissing{
		{Pool: "macos", Worker: "studio", Image: "ghcr.io/x/macos@sha256:1", Reason: why, Since: now.Add(-time.Hour), RetryAt: now.Add(time.Hour)},
		{Pool: "linux", Worker: "studio", Image: "ghcr.io/x/linux@sha256:2", Reason: why, Since: now.Add(-time.Hour), RetryAt: now.Add(time.Hour)},
	}
	elsewhere := orchard.VM{Name: "linux-mbp-0", Worker: "mbp", Status: "running"}

	got := HeldProblems(missing, []orchard.VM{elsewhere})
	if len(got) != 2 || got[0].VM != "linux-studio-0" || got[1].VM != "macos-studio-0" {
		t.Fatalf("held problems = %+v, want both of the studio's", got)
	}
	if got[0].Kind != ProblemImageUnavailable || !strings.Contains(got[0].Detail, "trace/BPT trap") || !got[0].Since.Equal(now.Add(-time.Hour)) {
		t.Errorf("held problem = %+v", got[0])
	}
	if n := UsableSlots("studio", 2, missing, []orchard.VM{elsewhere}); n != 0 {
		t.Errorf("a worker that can make no VM offers %d slots, want 0", n)
	}
	if n := UsableSlots("mbp", 2, missing, []orchard.VM{elsewhere}); n != 2 {
		t.Errorf("another worker offers %d slots, want 2", n)
	}

	// The retry is under way: the VM speaks for itself, and once it runs the slots are back.
	retry := orchard.VM{Name: "linux-studio-0", Worker: "studio", Status: "failed", StatusMessage: why}
	if got := HeldProblems(missing, []orchard.VM{retry}); len(got) != 1 || got[0].VM != "macos-studio-0" {
		t.Errorf("held problems beside a listed VM = %+v", got)
	}
	retry.Status = "running"
	if n := UsableSlots("studio", 2, missing, []orchard.VM{retry}); n != 2 {
		t.Errorf("a worker that made a VM offers %d slots, want 2", n)
	}
}

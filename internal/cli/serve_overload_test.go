package cli

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/gm2211/grove/internal/fleet"
	"github.com/gm2211/grove/internal/orchard"
)

// The job checks and the rollout must take an overloaded worker, which has no VMs on purpose, for a
// paused one: a test job that can't run there would make it go back from its grove (F3).
func TestWorkersWithVMs_AnOverloadedOneIsLeftAlone(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fleet.yaml")
	if err := os.WriteFile(path, []byte("pools:\n  - name: linux\n    image: ghcr.io/example/linux:1\n    perWorker: 1\n    cpu: 2\n    memory: 2048\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	loads := &fleet.HostLoads{Now: func() time.Time { return now }}
	for range 2 {
		loads.Observe("studio", fleet.HostLoad{Cores: 10, Load5: 50, MemoryMiB: 32768, Pressure: 1})
		now = now.Add(5 * time.Minute)
	}
	oc := &fakeReconcileOrchard{workers: []orchard.Worker{{Name: "studio"}, {Name: "mini"}}}
	got, err := workersWithVMs(context.Background(), path, oc, loads)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || !got[0].SchedulingPaused || got[1].SchedulingPaused {
		t.Fatalf("workers = %+v, want only the studio shown as paused", got)
	}
	if oc.workers[0].SchedulingPaused {
		t.Fatal("Orchard's own answer was changed")
	}
}

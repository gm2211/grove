package install

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gm2211/grove/internal/fleet"
)

// The starter fleet names what jobs can ask for, never where they run: it loads, selects no
// worker, and makes Linux VMs only on demand.
func TestStarterFleet_IsDynamic(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fleet.yaml")
	if err := os.WriteFile(path, []byte(starterFleetYAML()), 0o600); err != nil {
		t.Fatal(err)
	}
	spec, err := fleet.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range spec.Warnings() {
		if strings.Contains(w, "workerSelector") || strings.Contains(w, "preferWorkers") {
			t.Errorf("warning: %q", w)
		}
	}
	for _, p := range spec.Pools {
		if len(p.Labels) != 0 || len(p.WorkerSelector) != 0 || len(p.PreferWorkers) != 0 {
			t.Errorf("pool %s selects workers: labels=%v selector=%v", p.Name, p.Labels, p.WorkerSelector)
		}
		if p.Name == "linux" {
			if min, max := p.Bounds(); !p.Elastic() || min != 0 || max < 1 {
				t.Errorf("linux bounds %d..%d, want elastic from 0", min, max)
			}
		}
	}
}

// Both starter pools scale to zero: an idle fleet holds no VM.
func TestStarterFleet_ScalesToZero(t *testing.T) {
	for _, p := range starterFleetSpec().Pools {
		if min, max := p.Bounds(); !p.Elastic() || min != 0 || max < 1 {
			t.Errorf("pool %s bounds %d..%d, want elastic from 0", p.Name, min, max)
		}
	}
}

// An untouched older starter fleet (macos perWorker: 1) moves to today's; an edited one, or one
// already current, is left exactly as it is.
func TestStarterFleetMigration(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	path := filepath.Join(dir, "fleet.yaml")
	step := starterFleetMigrationStep(path)

	if ok, err := step.Check(ctx); err != nil || !ok {
		t.Fatalf("no file: Check = %v, %v; want true (config:fleet-yaml writes it)", ok, err)
	}

	legacy := renderFleetYAML(legacyStarterFleetSpec())
	if !strings.Contains(legacy, "perWorker: 1") {
		t.Fatalf("legacy rendering lost perWorker:\n%s", legacy)
	}
	if err := os.WriteFile(path, []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	if ok, _ := step.Check(ctx); ok {
		t.Fatal("legacy starter fleet: Check = true, want false")
	}
	if err := step.Apply(ctx); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(path)
	if string(got) != starterFleetYAML() {
		t.Fatalf("after Apply:\n%s\nwant:\n%s", got, starterFleetYAML())
	}
	if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o600 {
		t.Errorf("mode %v, want 0600", fi.Mode().Perm())
	}
	if ok, _ := step.Check(ctx); !ok {
		t.Fatal("current starter fleet: Check = false, want true")
	}

	edited := strings.Replace(legacy, "memory: 8192", "memory: 12288", 1)
	if err := os.WriteFile(path, []byte(edited), 0o600); err != nil {
		t.Fatal(err)
	}
	if ok, _ := step.Check(ctx); !ok {
		t.Fatal("edited fleet: Check = false, want true (left alone)")
	}
	if err := step.Apply(ctx); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(path); string(got) != edited {
		t.Fatal("edited fleet was rewritten")
	}
}

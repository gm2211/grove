package cli

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gm2211/grove/internal/config"
	"github.com/gm2211/grove/internal/install"
)

// The fleet grove runs on must stay valid: a release that refuses it takes that fleet down.
func TestPreflight_AcceptsTheLiveFleet(t *testing.T) {
	if err := preflight(&config.Config{Fleet: filepath.Join("testdata", "live-fleet.yaml")}); err != nil {
		t.Fatal(err)
	}
}

func TestPreflight_RefusesAFleetItCannotRun(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fleet.yaml")
	if err := os.WriteFile(path, []byte(`{"pools":[{"name":"Not A Name"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := preflight(&config.Config{Fleet: path}); err == nil || !strings.Contains(err.Error(), "invalid fleet") {
		t.Fatalf("err = %v", err)
	}
}

// A worker has no fleet file, or a config that names one it doesn't have.
func TestPreflight_NeedsNoFleetFile(t *testing.T) {
	for _, path := range []string{"", filepath.Join(t.TempDir(), "gone.yaml")} {
		if err := preflight(&config.Config{Fleet: path}); err != nil {
			t.Errorf("%q: %v", path, err)
		}
	}
}

// The version the guard went back from is not installed again; the next release is.
func TestUpdate_SkipsTheVersionThatKeptCrashing(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(install.ServerGuardDir(dir), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(install.ServerGuardDir(dir), "refused"), []byte("0.1.9\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	exe := filepath.Join(dir, "grove")
	if err := os.WriteFile(exe, []byte("#!/bin/sh\necho grove version 0.1.8\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	u := &updater{runner: install.ExecRunner{}, exe: exe, dir: dir}
	err := u.update(context.Background(), "v0.1.9", io.Discard)
	if err == nil || !strings.Contains(err.Error(), "went back to 0.1.8") {
		t.Fatalf("err = %v", err)
	}
	if _, err := os.Stat(u.pendingPath()); err == nil {
		t.Fatal("an update was started")
	}
}

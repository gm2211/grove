package install

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"

	"github.com/gm2211/grove/internal/fleet"
	"gopkg.in/yaml.v3"
)

// legacyStarterFleetSpec is the starter fleet an older grove wrote: the same, except that the
// macos pool kept one VM up on every Mac (perWorker: 1), idle or not.
func legacyStarterFleetSpec() fleet.Spec {
	spec := starterFleetSpec()
	for i := range spec.Pools {
		if spec.Pools[i].Name == "macos" {
			spec.Pools[i].MinPerWorker, spec.Pools[i].MaxPerWorker = nil, nil
			spec.Pools[i].PerWorker = 1
		}
	}
	return spec
}

// isLegacyStarterFleet reports whether data says exactly what an older grove's starter fleet
// said, so it can be replaced without losing anything the operator chose. Any edit (another
// image, size, pool, TTL or bound) makes it the operator's file, which is left alone.
func isLegacyStarterFleet(data []byte) bool {
	var spec fleet.Spec
	if err := yaml.Unmarshal(data, &spec); err != nil {
		return false
	}
	return reflect.DeepEqual(spec, legacyStarterFleetSpec())
}

// starterFleetMigrationStep moves an untouched older starter fleet to today's, whose macos pool
// scales to zero like linux. grove serve rereads fleet.yaml every tick, so the idle macOS VMs go
// after IdleTimeout with no restart.
func starterFleetMigrationStep(fleetPath string) Step {
	return Step{
		Name:        "config:fleet-scale-to-zero",
		Description: fmt.Sprintf("Let the starter %s's macos pool scale to zero (only if the file is unedited).", fleetPath),
		Check: func(ctx context.Context) (bool, error) {
			data, err := os.ReadFile(fleetPath)
			if os.IsNotExist(err) {
				return true, nil // config:fleet-yaml writes today's starter
			}
			if err != nil {
				return false, err
			}
			return !isLegacyStarterFleet(data), nil
		},
		Apply: func(ctx context.Context) error {
			data, err := os.ReadFile(fleetPath)
			if err != nil {
				return err
			}
			if !isLegacyStarterFleet(data) {
				return nil
			}
			if fi, err := os.Lstat(fleetPath); err != nil || !fi.Mode().IsRegular() {
				return err // a symlink or anything else is the operator's to change
			}
			return replaceFileAtomic(fleetPath, starterFleetYAML())
		},
	}
}

// replaceFileAtomic writes content beside path and renames it over path, so a reader (grove
// serve, every tick) never sees half a file.
func replaceFileAtomic(path, content string) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.WriteString(content); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// MigrateStarterFleet applies starterFleetMigrationStep to path, for grove serve at start: it
// reports whether the file was an untouched older starter fleet and has been replaced.
func MigrateStarterFleet(ctx context.Context, path string) (bool, error) {
	if path == "" {
		return false, nil
	}
	step := starterFleetMigrationStep(path)
	ok, err := step.Check(ctx)
	if err != nil || ok {
		return false, err
	}
	if err := step.Apply(ctx); err != nil {
		return false, err
	}
	ok, err = step.Check(ctx)
	return err == nil && ok, err
}

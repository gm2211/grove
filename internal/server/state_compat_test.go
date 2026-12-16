package server

import (
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/gm2211/grove/internal/statecompat"
)

func TestStateCompat(t *testing.T) {
	const id = "0123456789abcdef"
	// Spelled out, not taken from the constants: a grove refuses a whole devices.json that holds a
	// scope it doesn't know, so the previous release must know each scope this one issues.
	scopes := []string{"read", "dispatch", "dispatch:build", "dispatch:agent", "dispatch:shell",
		"operator", "broker", "emergency:cutoff", "worker:snooze:mac-1"}
	if os.Getenv(statecompat.ReadEnv) == "" {
		for scope := range validAccessScopes {
			if !slices.Contains(scopes, scope) {
				t.Errorf("add %q to this test's scopes", scope)
			}
		}
	}
	statecompat.Check(t, "devices.json",
		func(v *accessRecord) { v.ID, v.Scopes, v.TokenHash = id, scopes, strings.Repeat("ab", 32) },
		func(path string, v accessRecord) error {
			s := &AccessStore{path: path, credentials: map[string]accessRecord{v.ID: v}}
			return s.persistLocked()
		},
		func(path string) (accessRecord, error) {
			s, err := NewAccessStore(path)
			if err != nil {
				return accessRecord{}, err
			}
			return s.credentials[id], nil
		})
}

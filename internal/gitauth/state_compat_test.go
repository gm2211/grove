package gitauth

import (
	"testing"

	"github.com/gm2211/grove/internal/statecompat"
)

func TestStateCompat(t *testing.T) {
	statecompat.Check(t, "github.json", func(v *state) { v.Version, v.Legacy = stateVersion, false },
		func(path string, v state) error {
			s := &Store{path: path, state: v}
			return s.persistLocked()
		},
		func(path string) (state, error) {
			s, err := NewStore(path)
			if err != nil {
				return state{}, err
			}
			return s.state, nil
		})
}

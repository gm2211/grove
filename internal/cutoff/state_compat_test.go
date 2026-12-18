package cutoff

import (
	"testing"

	"github.com/gm2211/grove/internal/statecompat"
)

func TestStateCompat(t *testing.T) {
	statecompat.Check(t, "cutoff.json", func(v *State) { v.Version = stateVersion },
		func(path string, v State) error {
			return (&Store{path: path}).persist(v)
		},
		func(path string) (State, error) {
			s, err := Open(path)
			if err != nil {
				return State{}, err
			}
			return s.state, nil
		})
}

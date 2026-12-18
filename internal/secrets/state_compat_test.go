package secrets

import (
	"testing"

	"github.com/gm2211/grove/internal/statecompat"
)

func TestStateCompat(t *testing.T) {
	statecompat.Check(t, "secrets.json", func(v *record) { v.Name = "A_SECRET" },
		func(path string, v record) error {
			s := &Store{path: path, records: map[string]record{v.Name: v}}
			return s.persistLocked()
		},
		func(path string) (record, error) {
			s, err := NewStore(path)
			if err != nil {
				return record{}, err
			}
			return s.records["A_SECRET"], nil
		})
}

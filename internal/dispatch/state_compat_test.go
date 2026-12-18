package dispatch

import (
	"path/filepath"
	"testing"

	"github.com/gm2211/grove/internal/statecompat"
)

func TestStateCompat(t *testing.T) {
	statecompat.Check(t, "jobs.json", nil,
		func(path string, v record) error {
			s, err := newStore(path)
			if err != nil {
				return err
			}
			return s.put(&v)
		},
		func(path string) (record, error) {
			s, err := newStore(path)
			if err != nil || len(s.list()) != 1 {
				return record{}, err
			}
			return s.list()[0], nil
		})

	const id = "0123456789abcdef"
	statecompat.Check(t, id+".json", func(v *AttemptRecord) { v.JobID = id },
		func(path string, v AttemptRecord) error { return WriteAttempts(filepath.Dir(path), v) },
		func(path string) (AttemptRecord, error) {
			v, _, err := ReadAttempts(filepath.Dir(path), id)
			return v, err
		})
}

package dispatch

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

// record is what's persisted for one submitted job. It wraps the public Job (returned to API
// callers) with the bookkeeping needed to talk to Nomad: the actual dispatched Nomad job id.
//
// Job.ID is the id grove hands out to callers. It's minted before Dispatch is called (so it can
// be baked into the artifact_prefix meta the running task sees), so it is *not* literally Nomad's
// own dispatched-job id — that value is kept separately as NomadJobID and used for all
// ListAllocations/GetAllocation/StopJob calls.
type record struct {
	Job
	NomadJobID string `json:"nomadJobId"`
	// Placeholders maps each of the job's credentials (by Env) to the placeholder the job got,
	// so UpdateCredentials can put fresh tokens behind the same placeholders, and holds the clone
	// credential's placeholder under clonePlaceholderKey, so an update keeps its entry. A placeholder is
	// worthless without the in-memory registry entry, and it never leaves the record: the API
	// returns only Job.
	Placeholders map[string]string `json:"placeholders,omitempty"`
	// PendingSince, when later than SubmittedAt, is where the pending timeout starts counting:
	// the end of a snooze that kept the job queued (see PoolWaiter).
	PendingSince *time.Time `json:"pendingSince,omitempty"`
	// UnknownSince is when grove first saw each of the job's allocations "unknown" (Nomad lost
	// contact with its node). After Options.UnknownGrace it counts as lost (reschedule.go).
	UnknownSince map[string]time.Time `json:"unknownSince,omitempty"`
	// NotDispatched marks the record of a submit whose Dispatch answered with an error: the caller
	// was told it was refused, so an idempotency key never finds it. SweepUntil, while set, is
	// until when the reconcile sweep keeps looking for a copy Nomad may still have made of it
	// (service.notDispatched).
	NotDispatched bool       `json:"notDispatched,omitempty"`
	SweepUntil    *time.Time `json:"sweepUntil,omitempty"`
	// GPUMinMiB picks the job's GPU memory variant (gpuJobName), 0 for none.
	GPUMinMiB int `json:"gpuMinMiB,omitempty"`
}

// store is a thread-safe in-memory job store, persisted as JSON so history survives restarts.
type store struct {
	mu   sync.RWMutex
	path string
	jobs map[string]*record
}

func defaultStorePath() string {
	if base := os.Getenv("XDG_STATE_HOME"); base != "" {
		return filepath.Join(base, "grove", "jobs.json")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".local", "state", "grove", "jobs.json")
}

func newStore(path string) (*store, error) {
	s := &store{path: path, jobs: map[string]*record{}}
	if path == "" {
		return s, nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return s, nil
		}
		return nil, err
	}
	if len(data) == 0 {
		return s, nil
	}
	var recs []*record
	if err := json.Unmarshal(data, &recs); err != nil {
		return nil, err
	}
	for _, r := range recs {
		s.jobs[r.ID] = r
	}
	return s, nil
}

func (s *store) put(r *record) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := *r
	s.jobs[r.ID] = &cp
	return s.persistLocked()
}

func (s *store) get(id string) (*record, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	r, ok := s.jobs[id]
	if !ok {
		return nil, false
	}
	cp := *r
	return &cp, true
}

// findByIdempotencyKey returns the first record submitted by submittedBy whose
// JobRequest.IdempotencyKey matches key. Keys are per submitter: another caller reusing (or
// guessing) a key gets its own job, never a replay of someone else's.
// Linear scan over s.jobs is fine — job counts are small.
func (s *store) findByIdempotencyKey(key, submittedBy string) (*record, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, r := range s.jobs {
		if r.Request.IdempotencyKey == key && r.Request.SubmittedBy == submittedBy && !r.NotDispatched {
			cp := *r
			return &cp, true
		}
	}
	return nil, false
}

func (s *store) list() []record {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]record, 0, len(s.jobs))
	for _, r := range s.jobs {
		out = append(out, *r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].SubmittedAt.Before(out[j].SubmittedAt) })
	return out
}

// forget drops id's record from memory; the next write leaves it out of the file. Callers hold
// the job's lock (service.lockJob).
func (s *store) forget(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.jobs, id)
}

// persist writes the whole store to disk.
func (s *store) persist() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.persistLocked()
}

// persistLocked writes the whole store to disk. Callers must hold s.mu.
func (s *store) persistLocked() error {
	if s.path == "" {
		return nil
	}
	out := make([]*record, 0, len(s.jobs))
	for _, r := range s.jobs {
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].SubmittedAt.Before(out[j].SubmittedAt) })
	data, err := json.MarshalIndent(out, "", "  ")
	if err != nil {
		return err
	}
	// A write that fails part way (a full disk) must not leave its partial copy behind.
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, s.path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

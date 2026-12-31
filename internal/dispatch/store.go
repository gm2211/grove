package dispatch

import (
	"crypto/sha256"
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
	// saved is the digest of each job's record as put last wrote it, without its waiting fields.
	saved map[string][sha256.Size]byte
	// failed: the last write failed, so the next put writes whatever it changes.
	failed    bool
	writtenAt time.Time
	now       func() time.Time
}

// waitingWriteEvery is how often a job's waiting fields alone get the file rewritten. They follow
// the fleet from second to second (a Mac's load is in the reason), every reconcile of a queued job
// sets them, and the file is written whole: on 2026-12-31 followers of a few queued jobs had grove
// writing 22 MB every second. A crash loses at most this much of how long a job was held.
const waitingWriteEvery = 30 * time.Second

// durableDigest is r's digest without the fields that only say why and since when it waits.
func durableDigest(r *record) ([sha256.Size]byte, error) {
	cp := *r
	cp.PendingSince, cp.PendingReason, cp.QueuedUntil = nil, "", nil
	data, err := json.Marshal(&cp)
	return sha256.Sum256(data), err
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
	s := &store{path: path, jobs: map[string]*record{}, saved: map[string][sha256.Size]byte{}, now: time.Now}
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

// put keeps r and writes the file, unless nothing but r's waiting fields changed since the last
// write: those wait for the next write of anything, or waitingWriteEvery.
func (s *store) put(r *record) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := *r
	s.jobs[r.ID] = &cp
	// Compared with what was written, not with the record in memory: callers' copies share its
	// pointers, so a change made through one would look like no change.
	digest, err := durableDigest(&cp)
	if err != nil {
		return err
	}
	if was, ok := s.saved[r.ID]; ok && was == digest && !s.failed && s.now().Sub(s.writtenAt) < waitingWriteEvery {
		return nil
	}
	if err := s.persistLocked(); err != nil {
		return err
	}
	s.saved[r.ID] = digest
	return nil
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
	delete(s.saved, id)
}

// persist writes the whole store to disk.
func (s *store) persist() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.persistLocked()
}

// persistLocked writes the whole store to disk. Callers must hold s.mu.
func (s *store) persistLocked() (err error) {
	if s.path == "" {
		return nil
	}
	defer func() {
		s.failed = err != nil
		if err == nil {
			s.writtenAt = s.now()
		}
	}()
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

package dispatch

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// newCountingStore returns a store, a clock to move, and a func saying whether the file was
// rewritten since it was last asked.
func newCountingStore(t *testing.T) (*store, *time.Time, func() bool) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "jobs.json")
	s, err := newStore(path)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	s.now = func() time.Time { return now }
	return s, &now, func() bool {
		_, err := os.Stat(path)
		_ = os.Remove(path) // a write brings it back
		return err == nil
	}
}

func mustPut(t *testing.T, s *store, r *record) {
	t.Helper()
	if err := s.put(r); err != nil {
		t.Fatal(err)
	}
}

func TestStorePut_AWaitingJobDoesNotRewriteTheHistoryEachTime(t *testing.T) {
	s, now, written := newCountingStore(t)
	rec := &record{Job: Job{ID: "a", Status: StatusPending, SubmittedAt: *now}}
	mustPut(t, s, rec)
	if !written() {
		t.Fatal("a new job was not written")
	}
	for i := range 20 {
		*now = now.Add(time.Second)
		at := *now
		rec.PendingSince, rec.QueuedUntil = &at, &at
		rec.PendingReason = "overloaded: load " + string(rune('a'+i))
		mustPut(t, s, rec)
	}
	if written() {
		t.Fatal("the whole history was rewritten for a job that only waited")
	}
	if got, _ := s.get("a"); got.PendingReason != rec.PendingReason || !got.PendingSince.Equal(*now) {
		t.Fatal("the reason it waits is not the latest one")
	}
	*now = now.Add(waitingWriteEvery)
	mustPut(t, s, rec)
	again, err := newStore(s.path)
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := again.get("a"); !ok || got.PendingSince == nil || got.PendingReason != rec.PendingReason {
		t.Fatal("how long the job was held never reached the file")
	}
}

func TestStorePut_EveryOtherChangeIsWrittenAtOnce(t *testing.T) {
	s, _, written := newCountingStore(t)
	rec := &record{Job: Job{ID: "a", Status: StatusPending, Placement: &Placement{AllocID: "x"}}}
	mustPut(t, s, rec)
	written()
	for name, change := range map[string]func(){
		"status":                   func() { rec.Status = StatusRunning },
		"nomad job":                func() { rec.NomadJobID = "n2" },
		"through a shared pointer": func() { rec.Placement.VMID = "vm" },
		"unknown since":            func() { rec.UnknownSince = map[string]time.Time{"x": time.Now()} },
	} {
		change()
		mustPut(t, s, rec)
		if !written() {
			t.Errorf("%s: the change was not written", name)
		}
	}
	s.forget("a")
	mustPut(t, s, rec)
	if !written() {
		t.Error("a forgotten job put back was not written")
	}
}

func TestStorePut_AFailedWriteIsTriedAgain(t *testing.T) {
	s, _, _ := newCountingStore(t)
	rec := &record{Job: Job{ID: "a", Status: StatusPending}}
	mustPut(t, s, rec)
	path := s.path
	s.path = filepath.Join(filepath.Dir(path), "missing", "jobs.json")
	rec.Status = StatusRunning
	if err := s.put(rec); err == nil {
		t.Fatal("a failed write said nothing")
	}
	s.path = path
	mustPut(t, s, &record{Job: Job{ID: "a", Status: StatusRunning}})
	again, err := newStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := again.get("a"); got.Status != StatusRunning {
		t.Fatal("the change whose write failed never reached the file")
	}
}

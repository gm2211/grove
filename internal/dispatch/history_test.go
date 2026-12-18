package dispatch

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func TestExpireHistoryBoundsTheJobHistory(t *testing.T) {
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	ago := func(d time.Duration) *time.Time { t := now.Add(-d); return &t }
	day := 24 * time.Hour
	path := filepath.Join(t.TempDir(), "jobs.json")
	old := historyMax
	historyMax = 5
	t.Cleanup(func() { historyMax = old })
	svc, err := New(&fakeNomad{}, Options{StorePath: path})
	if err != nil {
		t.Fatal(err)
	}
	s := svc.(*service)
	for _, r := range []record{
		{Job: Job{ID: "old-ok", Status: StatusSuccess, SubmittedAt: *ago(40 * day), FinishedAt: ago(40 * day)}},
		{Job: Job{ID: "old-failed", Status: StatusFailed, SubmittedAt: *ago(31 * day), FinishedAt: ago(31 * day)}},
		// Not terminal: never dropped, however old.
		{Job: Job{ID: "old-running", Status: StatusRunning, SubmittedAt: *ago(60 * day)}},
		// A refused submit whose sweep window is still open stays.
		{Job: Job{ID: "old-sweeping", Status: StatusFailed, SubmittedAt: *ago(50 * day), FinishedAt: ago(50 * day)}, NotDispatched: true, SweepUntil: ago(-time.Hour)},
		// Over HistoryMax: the oldest finished go first, but never one inside PoisonMemory.
		{Job: Job{ID: "week-ok", Status: StatusSuccess, SubmittedAt: *ago(7 * day), FinishedAt: ago(7 * day)}},
		{Job: Job{ID: "two-days", Status: StatusCanceled, SubmittedAt: *ago(2 * day), FinishedAt: ago(2 * day)}},
		{Job: Job{ID: "hour-lost", Status: StatusLost, SubmittedAt: *ago(time.Hour), FinishedAt: ago(time.Hour)}},
		{Job: Job{ID: "hour-ok", Status: StatusSuccess, SubmittedAt: *ago(2 * time.Hour), FinishedAt: ago(time.Hour)}},
		{Job: Job{ID: "pending", Status: StatusPending, SubmittedAt: now}},
	} {
		r := r
		if err := s.store.put(&r); err != nil {
			t.Fatal(err)
		}
	}

	// The sweep's retention pass runs it, with no artifact store configured too.
	s.expireArtifacts(t.Context(), now)

	var kept []string
	for _, r := range s.store.list() {
		kept = append(kept, r.ID)
	}
	slices.Sort(kept)
	// 9 records, max 5: the two past retention go, then week-ok and two-days (oldest finished
	// outside PoisonMemory). That leaves 5.
	want := []string{"hour-lost", "hour-ok", "old-running", "old-sweeping", "pending"}
	if !slices.Equal(kept, want) {
		t.Fatalf("kept %v, want %v", kept, want)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var onDisk []record
	if err := json.Unmarshal(data, &onDisk); err != nil || len(onDisk) != len(want) {
		t.Fatalf("jobs.json holds %d records (%v), want %d", len(onDisk), err, len(want))
	}
	if _, err := os.Stat(path + ".tmp"); !os.IsNotExist(err) {
		t.Fatalf("a temporary copy was left behind: %v", err)
	}
	if _, err := s.Get(t.Context(), "old-ok"); err == nil {
		t.Fatal("a dropped job is still served")
	}
}

func TestStorePersistRemovesItsPartialCopyOnFailure(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "jobs.json")
	st, err := newStore(path)
	if err != nil {
		t.Fatal(err)
	}
	// The rename fails (a directory is in the way); the staged copy must not stay.
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(path, "x"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := st.put(&record{Job: Job{ID: "a"}}); err == nil {
		t.Fatal("put succeeded with a directory in the way")
	}
	if _, err := os.Stat(path + ".tmp"); !os.IsNotExist(err) {
		t.Fatalf("staged copy left behind: %v", err)
	}
}

package dispatch

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/gm2211/grove/internal/nomad"
)

// While workers of its pool are overloaded a job waits past the ordinary pending timeout, with the
// reason shown and no promised time, but not forever: overloadWait after its submission the timeout
// runs again.
func TestOverload_JobsWaitButNotForever(t *testing.T) {
	w := fakeWaiter{
		fakePoolHealth: fakePoolHealth{"macos": "enrollment failing"},
		reason:         "queued: every worker for pool macos is held back (overloaded: studio: load 51 on 10 cores)",
		exclusive:      true,
	}
	nc, svc, job := waitSetup(t, w)
	nc.evaluationsByJob = map[string][]nomad.Evaluation{"grove-shell-macos/dispatch-1": noLinuxNodes()}

	got, err := svc.Get(context.Background(), job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != StatusPending || got.PendingReason != w.reason || got.QueuedUntil != nil {
		t.Fatalf("status %v (%v), reason %q, until %v; want it queued with the reason and no end",
			got.Status, got.FailureReason, got.PendingReason, got.QueuedUntil)
	}

	s := svc.(*service)
	rec, ok := s.store.get(job.ID)
	if !ok {
		t.Fatal("no record")
	}
	old := time.Now().UTC().Add(-overloadWait - time.Minute)
	rec.SubmittedAt, rec.PendingSince = old, &old
	if err := s.store.put(rec); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	delete(s.cache, job.ID)
	s.mu.Unlock()
	if got, err = svc.Get(context.Background(), job.ID); err != nil {
		t.Fatal(err)
	}
	if got.Status != StatusLost || got.FailureReason == nil || !strings.Contains(*got.FailureReason, "studio: load 51") {
		t.Fatalf("status %v (%v), want lost, naming the overload", got.Status, got.FailureReason)
	}
}

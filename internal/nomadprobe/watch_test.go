package nomadprobe

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gm2211/grove/internal/orchard"
)

// watchWorld is a Watch whose test jobs answer whatever the test says.
type watchWorld struct {
	*Watch
	mu      sync.Mutex
	now     time.Time
	version string
	workers []orchard.Worker
	answer  Result
	runs    int
}

func (f *watchWorld) Run(_ context.Context, _, _ string) Result {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.runs++
	return f.answer
}

var (
	passed = Result{Done: true, VMs: []VMResult{{VM: "macos-a-0", Status: StatusOK}}}
	noVM   = Result{Done: true, Note: noteNoVM}
)

func newWatchWorld() *watchWorld {
	f := &watchWorld{now: time.Unix(1_800_000_000, 0), version: "0.1.8", workers: []orchard.Worker{{Name: "a"}}, answer: passed}
	f.Watch = &Watch{Prober: f, Now: func() time.Time { return f.now },
		Version: func(string) string { return f.version },
		Workers: func(context.Context) ([]orchard.Worker, error) { return f.workers, nil }}
	return f
}

// pass ticks every minute for d.
func (f *watchWorld) pass(d time.Duration) {
	for end := f.now.Add(d); f.now.Before(end); f.now = f.now.Add(time.Minute) {
		f.Tick(context.Background())
	}
}

func TestWatch_ChecksAfterAnUpdateAndOnSchedule(t *testing.T) {
	f := newWatchWorld()
	f.pass(time.Hour)
	if f.runs != 1 {
		t.Fatalf("%d checks in the first hour, want 1", f.runs)
	}
	f.version = "0.1.9"
	f.pass(CheckAfterUpdate + 2*time.Minute)
	if f.runs != 2 {
		t.Fatalf("%d checks after an update, want 2", f.runs)
	}
	f.pass(CheckEvery + time.Minute)
	if f.runs != 3 {
		t.Fatalf("%d checks six hours later, want 3", f.runs)
	}
}

// 2026-12-16: every worker updated to a version that could start no VM.
func TestWatch_AnUpdateThatLeavesNoVMIsAProblemUntilAJobRuns(t *testing.T) {
	f := newWatchWorld()
	f.pass(time.Hour)
	f.version, f.answer = "0.1.9", noVM
	f.pass(20 * time.Minute)
	if p := f.Problems(); len(p) != 0 {
		t.Fatalf("a problem while new VMs may still be booting: %+v", p)
	}
	f.pass(30 * time.Minute)
	p := f.Problems()
	if len(p) != 1 || p[0].Worker != "a" || p[0].Grove != "0.1.9" || !strings.Contains(p[0].Detail, "no running VM") {
		t.Fatalf("problems = %+v", p)
	}
	f.answer = passed
	f.pass(CheckRetry + time.Minute)
	if p := f.Problems(); len(p) != 0 {
		t.Fatalf("still a problem after a job ran: %+v", p)
	}
}

// What says nothing about the worker is never held against it.
func TestWatch_OnlyTheWorkersOwnFailuresCount(t *testing.T) {
	for name, res := range map[string]Result{
		"refused":                {Done: true, Refused: true, Note: "already running"},
		"cut off":                {},
		"control plane's Nomad":  {Done: true, VMs: []VMResult{{VM: "v", Status: StatusFailed, Detail: noteNoNodes + "refused"}}},
		"unreadable fleet":       {Done: true, Note: "cannot read the fleet spec: x"},
		"only sealed or GPU VMs": {Done: true, Note: noteUntested},
	} {
		f := newWatchWorld()
		f.answer = res
		f.pass(2 * time.Hour)
		if p := f.Problems(); len(p) != 0 || f.runs == 0 {
			t.Errorf("%s: %d checks, problems %+v", name, f.runs, p)
		}
	}
}

func TestWatch_LeavesOfflineAndPausedWorkersAlone(t *testing.T) {
	for _, w := range []orchard.Worker{{Name: "a", Offline: true}, {Name: "a", SchedulingPaused: true}} {
		f := newWatchWorld()
		f.answer = noVM
		f.pass(time.Hour)
		if len(f.Problems()) != 1 {
			t.Fatal("not a problem before it left")
		}
		runs := f.runs
		f.workers = []orchard.Worker{w}
		f.pass(time.Hour)
		if f.runs != runs || len(f.Problems()) != 0 {
			t.Errorf("%+v: checked %d more times, problems %+v", w, f.runs-runs, f.Problems())
		}
	}
}

// A Mac that ran no job before an update proves nothing about the update; one that did, does.
func TestWatch_ProofTellsAnUpdatesFailuresFromOlderOnes(t *testing.T) {
	f := newWatchWorld()
	f.pass(time.Hour)
	if got := f.Proof("a", "0.1.8"); got != (Proof{Passed: true}) {
		t.Fatalf("after a pass: %+v", got)
	}
	if got := f.Verdict("a", "0.1.8"); got != VerdictPassed {
		t.Fatalf("verdict after a pass: %q", got)
	}
	f.version, f.answer = "0.1.9", noVM
	f.pass(20 * time.Minute)
	if got := f.Verdict("a", "0.1.9"); got != "" {
		t.Fatalf("verdict while VMs may be booting: %q", got)
	}
	f.pass(40 * time.Minute)
	if got := f.Verdict("a", "0.1.9"); got != VerdictFailing {
		t.Fatalf("verdict on the update that broke it: %q", got)
	}
	if got := f.Proof("a", "0.1.9"); got != (Proof{Failing: true}) {
		t.Fatalf("broken by the update: %+v", got)
	}
	f.version = "0.1.10"
	f.pass(time.Hour)
	if got := f.Proof("a", "0.1.10"); got != (Proof{Failing: true, Broken: true}) {
		t.Fatalf("broken before the update: %+v", got)
	}
	if got := f.Verdict("a", "0.1.10"); got != "" {
		t.Fatalf("a version blamed for older trouble: %q", got)
	}
	if got := f.Proof("a", "0.1.9"); got != (Proof{}) {
		t.Fatalf("a version it no longer runs: %+v", got)
	}
}

// 2027-01-01: an update rebuilt a Mac's VMs, the check found none up, and the rollout stopped for a
// version that was fine.
func TestWatch_VMsStillBootingAfterAnUpdateProveNothing(t *testing.T) {
	notReady := Result{Done: true, VMs: []VMResult{{VM: "l", Status: StatusOK}, {VM: "m", Status: StatusNotReady, Detail: "no node"}}}
	for name, res := range map[string]Result{"no VM": noVM, "not in Nomad": notReady} {
		f := newWatchWorld()
		f.pass(time.Hour)
		f.version, f.answer = "0.1.9", res
		f.pass(CheckAfterUpdate + 5*time.Minute)
		if got := f.Proof("a", "0.1.9"); got != (Proof{}) {
			t.Errorf("%s: proof while VMs boot: %+v", name, got)
		}
		f.answer = passed
		f.pass(BootRetry + time.Minute)
		if got := f.Proof("a", "0.1.9"); got != (Proof{Passed: true}) {
			t.Errorf("%s: not proven soon after the VMs came up: %+v", name, got)
		}
	}
}

func TestWatch_BootingExcusesOnlyVMsThatAreNotUpAndNotForLong(t *testing.T) {
	f := newWatchWorld()
	f.pass(time.Hour)
	f.version, f.answer = "0.1.9", noVM
	f.pass(BootGrace + 2*time.Minute)
	if got := f.Proof("a", "0.1.9"); got != (Proof{Failing: true}) {
		t.Errorf("no VM came up within the grace: %+v", got)
	}

	f = newWatchWorld()
	f.pass(time.Hour)
	f.version = "0.1.9"
	f.answer = Result{Done: true, VMs: []VMResult{{VM: "l", Status: StatusNotReady}, {VM: "m", Status: StatusFailed, Detail: "exit 1"}}}
	f.pass(CheckAfterUpdate + 2*time.Minute)
	if got := f.Proof("a", "0.1.9"); got != (Proof{Failing: true}) {
		t.Errorf("a VM that took the job and did not run it: %+v", got)
	}
}

package cli

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/gm2211/grove/internal/dispatch"
)

// A look that finds a job running is repeated a minute later, not half an hour later.
func TestControllerHealLoop_LooksAgainSoonWhileBusy(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var waits []time.Duration
	after := func(d time.Duration) <-chan time.Time {
		waits = append(waits, d)
		c := make(chan time.Time, 1)
		if len(waits) == 5 {
			cancel() // c stays empty: only the cancelled context ends the loop
			return c
		}
		c <- time.Time{}
		return c
	}
	busy := []bool{true, true, false, false}
	looks := 0
	controllerHealLoop(ctx, after, func() bool { looks++; return busy[looks-1] })
	want := []time.Duration{controllerHealFirst, controllerHealBusy, controllerHealBusy, controllerHealInterval, controllerHealInterval}
	if !slices.Equal(waits, want) || looks != 4 {
		t.Fatalf("waits = %v after %d looks, want %v after 4", waits, looks, want)
	}
}

// Only a job that reaches its VM through Orchard, or one grove can't place, keeps the controller
// from ever reloading.
func TestControllerUse(t *testing.T) {
	pools := []dispatch.PoolConfig{{Name: "macos"}, {Name: "linux"}, {Name: "sealed", Isolated: true}}
	job := func(pool string, st dispatch.Status) dispatch.Job {
		return dispatch.Job{Request: dispatch.JobRequest{Pool: pool}, Status: st}
	}
	fellBack := job("macos", dispatch.StatusRunning)
	fellBack.Fallback = &dispatch.Fallback{To: "sealed"}
	for name, tc := range map[string]struct {
		jobs []dispatch.Job
		want controllerBusy
	}{
		"no job":          {nil, controllerIdle},
		"only ended jobs": {[]dispatch.Job{job("sealed", dispatch.StatusSuccess)}, controllerIdle},
		"shared jobs":     {[]dispatch.Job{job("macos", dispatch.StatusRunning), job("linux", dispatch.StatusPending)}, controllerJobs},
		"a sealed job":    {[]dispatch.Job{job("macos", dispatch.StatusRunning), job("sealed", dispatch.StatusPending)}, controllerInUse},
		"an unknown pool": {[]dispatch.Job{job("new", dispatch.StatusRunning)}, controllerInUse},
		"moved to sealed": {[]dispatch.Job{fellBack}, controllerInUse},
	} {
		if got := controllerUse(tc.jobs, pools); got != tc.want {
			t.Errorf("%s: controllerUse = %v, want %v", name, got, tc.want)
		}
	}
}

func TestControllerHealGate_StopsWaitingForAQuietMoment(t *testing.T) {
	start := time.Date(2026, 12, 27, 8, 0, 0, 0, time.UTC)
	at := func(min int) time.Time { return start.Add(time.Duration(min) * time.Minute) }
	var g controllerHealGate
	if !g.mayAct(controllerIdle, at(0)) {
		t.Fatal("an idle fleet must not wait")
	}
	for min := 1; min < 31; min++ {
		if g.mayAct(controllerJobs, at(min)) {
			t.Fatalf("acted under a job after %d minutes", min-1)
		}
	}
	if g.mayAct(controllerInUse, at(31)) {
		t.Fatal("acted while a job reaches its VM through Orchard")
	}
	if !g.mayAct(controllerJobs, at(32)) {
		t.Fatal("still waiting after half an hour of shared jobs")
	}
	if g.mayAct(controllerJobs, at(33)) {
		t.Fatal("the wait did not start over after acting")
	}
}

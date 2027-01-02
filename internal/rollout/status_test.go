package rollout

import (
	"strings"
	"testing"
	"time"

	"github.com/gm2211/grove/internal/nomadprobe"
	"github.com/gm2211/grove/internal/server"
)

// states is each machine's state in Status, in order: "a=current b=queued".
func (w *world) states() string {
	var out []string
	for _, m := range w.Status().Machines {
		out = append(out, m.Name+"="+m.State)
	}
	return strings.Join(out, " ")
}

func (w *world) wantStates(t *testing.T, step, want string) {
	t.Helper()
	if got := w.states(); got != want {
		t.Fatalf("%s: states = %q, want %q", step, got, want)
	}
}

// Status follows the order: the first worker updating and the rest queued, then checked, then
// through, with the control plane free only at the end.
func TestStatusFollowsTheOrder(t *testing.T) {
	w := newWorld("a", "own", "z")
	w.Own = "own"
	w.after(time.Minute)
	w.wantStates(t, "start", "a=updating z=queued own=queued")
	st := w.Status()
	if st.Target != "0.2.0" || st.Done || st.Stopped != nil || !st.Ordered || st.Waiting == "" {
		t.Fatalf("start: %+v", st)
	}
	if st.Machines[0].Since.IsZero() || !st.Machines[2].Own {
		t.Fatalf("turn time or own machine missing: %+v", st.Machines)
	}
	w.updated("a", nomadprobe.Proof{})
	w.after(time.Minute)
	w.wantStates(t, "a on it", "a=checking z=queued own=queued")
	w.proofs["a"] = ok
	w.updated("z", ok)
	w.updated("own", ok)
	w.after(time.Minute)
	w.wantStates(t, "all through", "a=current z=current own=current")
	if st := w.Status(); !st.Done || st.Waiting != "" {
		t.Fatalf("all through: %+v", st)
	}
}

// A version that breaks a worker stops, and Status says where and why.
func TestStatusNamesTheStop(t *testing.T) {
	w := newWorld("a", "b")
	w.after(time.Minute)
	w.updated("a", failing)
	w.after(time.Minute)
	st := w.Status()
	if st.Stopped == nil || *st.Stopped != (server.RolloutStop{Version: "0.2.0", Machine: "a", Reason: server.RolloutStopFailing}) {
		t.Fatalf("stop = %+v", st.Stopped)
	}
	w.wantStates(t, "a failing", "a=failing b=queued")

	w.versions["a"], w.refused["a"] = "0.1.0", "0.2.0"
	w.after(time.Minute)
	st = w.Status()
	if st.Stopped == nil || st.Stopped.Reason != server.RolloutStopWentBack || st.Stopped.Machine != "a" {
		t.Fatalf("went back: %+v", st.Stopped)
	}
	w.wantStates(t, "a went back", "a=went-back b=queued")

	w.latest = "v0.2.1"
	w.after(LookEvery)
	if st := w.Status(); st.Stopped != nil || st.Target != "0.2.1" {
		t.Fatalf("a newer release still stopped: %+v", st)
	}
}

// Workers that can't take their turn are named as such, never as queued forever.
func TestStatusNamesWorkersOutOfTheOrder(t *testing.T) {
	w := newWorld("a", "b", "c", "d")
	w.workers[0].Offline = true
	w.workers[1].SchedulingPaused = true
	w.modes["c"] = server.UpdateModeManual
	w.after(time.Minute)
	w.wantStates(t, "start", "c=manual d=updating a=away b=away")
	w.after(TurnPatience)
	w.wantStates(t, "d slow", "c=manual d=slow a=away b=away")
}

// A worker that ran no job before the update either is unproven, not failing.
func TestStatusUnprovenIsNotAStop(t *testing.T) {
	w := newWorld("a", "b")
	w.after(time.Minute)
	w.updated("a", broken)
	w.after(time.Minute)
	if st := w.Status(); st.Stopped != nil {
		t.Fatalf("a worker broken before stopped the rollout: %+v", st.Stopped)
	}
	w.wantStates(t, "a unproven", "a=unproven b=updating")
}

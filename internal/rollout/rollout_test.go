package rollout

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/gm2211/grove/internal/nomadprobe"
	"github.com/gm2211/grove/internal/orchard"
	"github.com/gm2211/grove/internal/server"
)

// world is a fleet of workers with the versions and proofs the test gives them.
type world struct {
	*Rollout
	now      time.Time
	latest   string
	workers  []orchard.Worker
	versions map[string]string
	modes    map[string]string
	proofs   map[string]nomadprobe.Proof
	refused  map[string]string
}

func newWorld(names ...string) *world {
	w := &world{now: time.Unix(1_800_000_000, 0), latest: "v0.2.0", versions: map[string]string{}, modes: map[string]string{}, proofs: map[string]nomadprobe.Proof{}, refused: map[string]string{}}
	for _, n := range names {
		w.workers = append(w.workers, orchard.Worker{Name: n})
		w.versions[n], w.modes[n] = "0.1.0", server.UpdateModeAuto
	}
	w.Rollout = &Rollout{
		Now:     func() time.Time { return w.now },
		Latest:  func(context.Context) (string, error) { return w.latest, nil },
		Workers: func(context.Context) ([]orchard.Worker, error) { return w.workers, nil },
		Report: func(n string) (server.GroveReport, time.Time) {
			if w.versions[n] == "" {
				return server.GroveReport{}, time.Time{}
			}
			return server.GroveReport{Version: w.versions[n], UpdateMode: w.modes[n], Refused: w.refused[n]}, w.now
		},
		Proof: func(n, _ string) nomadprobe.Proof { return w.proofs[n] },
	}
	return w
}

// turns is who may update after the next minute's tick; "+self" is the control plane.
func (w *world) after(d time.Duration) string {
	w.now = w.now.Add(d)
	w.Tick(context.Background())
	var out []string
	for _, wrk := range w.workers {
		if w.Allowed(wrk.Name) == strings.TrimPrefix(w.latest, "v") {
			out = append(out, wrk.Name)
		}
	}
	if !w.Hold() {
		out = append(out, "+self")
	}
	return strings.Join(out, " ")
}

func (w *world) want(t *testing.T, step, want string) {
	t.Helper()
	if got := w.after(time.Minute); got != want {
		t.Fatalf("%s: may update = %q, want %q", step, got, want)
	}
}

func (w *world) updated(n string, p nomadprobe.Proof) {
	w.versions[n], w.proofs[n] = strings.TrimPrefix(w.latest, "v"), p
}

var (
	ok      = nomadprobe.Proof{Passed: true}
	failing = nomadprobe.Proof{Failing: true}
	broken  = nomadprobe.Proof{Failing: true, Broken: true}
)

func TestOneWorkerThenTheRestThenTheControlPlane(t *testing.T) {
	w := newWorld("a", "own", "z")
	w.Own = "own"
	w.want(t, "start", "a")
	w.updated("a", nomadprobe.Proof{})
	w.want(t, "a not checked yet", "a")
	w.proofs["a"] = ok
	w.want(t, "a passed", "a z")
	w.updated("z", ok)
	w.want(t, "z passed; the control plane's own Mac is last", "a own z")
	if w.Allowed("gpu-node") != "" {
		t.Fatal("a GPU node went before the workers were through")
	}
	w.updated("own", ok)
	w.want(t, "all passed", "a own z +self")
	if w.Allowed("gpu-node") != "0.2.0" {
		t.Fatal("a GPU node is still held")
	}
}

// 2026-12-16: the first worker to update ran no VM any more. Nobody else gets that version, and
// the next release starts with that worker again.
func TestAVersionThatBreaksTheFirstWorkerGoesNoFurther(t *testing.T) {
	w := newWorld("a", "b")
	w.want(t, "start", "a")
	w.updated("a", failing)
	for range 100 {
		w.want(t, "a broken", "a")
		w.now = w.now.Add(time.Hour)
	}
	w.latest = "v0.2.1"
	w.want(t, "the fix", "a")
	w.updated("a", ok)
	w.want(t, "fixed", "a b")
}

// A worker that ran no job before the update doesn't block it, but doesn't prove it either.
func TestAWorkerBrokenBeforeProvesNothing(t *testing.T) {
	w := newWorld("a", "b")
	w.after(time.Minute)
	w.updated("a", broken)
	w.want(t, "a was broken before", "a b")
	w.updated("b", ok)
	w.want(t, "b proves it", "a b +self")

	w = newWorld("a")
	w.after(time.Minute)
	w.updated("a", broken)
	w.want(t, "nothing proves it", "a")
}

func TestWorkersThatCannotTakeTheirTurn(t *testing.T) {
	w := newWorld("a", "b", "c", "d")
	w.workers[0].Offline = true
	w.workers[1].SchedulingPaused = true
	w.modes["c"] = server.UpdateModeManual
	w.want(t, "offline, paused and manual are passed over", "d")
	if got := w.after(TurnPatience); got != "d +self" && got != "a b c d +self" {
		t.Fatalf("a worker that never updates blocks the rest: %q", got)
	}

	w = newWorld("a", "b")
	w.versions["a"] = ""
	w.want(t, "a has not reported yet", "")
	if got := w.after(ReportGrace); got != "b" {
		t.Fatalf("a never reports: %q", got)
	}
}

// A worker that went back is older than the release again. That is no new turn, for anyone, however
// long it waits and even after the control plane restarted.
func TestAVersionAWorkerWentBackFromIsOver(t *testing.T) {
	w := newWorld("a", "b")
	w.want(t, "start", "a")
	w.refused["a"] = "0.2.0"
	w.want(t, "a went back", "")
	if got := w.after(2 * TurnPatience); got != "" {
		t.Fatalf("offered again after a while: %q", got)
	}
	w.turns, w.target, w.looked = nil, "", time.Time{} // restarted
	w.want(t, "restarted", "")
	w.latest = "v0.2.1"
	w.Refresh()
	w.want(t, "a newer release", "a")
}

// 2026-12-26: right after the control plane restarted on 0.1.121, a tick that found every worker
// away called the release done, and the workers read "checking" under a done rollout for an hour.
func TestAFleetThatIsAwayAtStartIsNotThrough(t *testing.T) {
	w := newWorld("a", "b")
	for n := range w.versions {
		w.updated(n, nomadprobe.Proof{})
	}
	w.workers[0].Offline, w.workers[1].Offline = true, true
	w.want(t, "every worker away just after a restart", "")
	if !w.Hold() {
		t.Fatal("the release is done before any worker was checked")
	}
	w.workers[0].Offline, w.workers[1].Offline = false, false
	w.want(t, "back, not checked yet", "")
	if !w.Hold() || w.Status().Done {
		t.Fatal("done while no worker was checked")
	}
	w.proofs["a"], w.proofs["b"] = ok, ok
	w.want(t, "both passed", "a b +self")

	away := newWorld("a")
	away.workers[0].Offline = true
	away.want(t, "away at the start", "")
	if got := away.after(ReportGrace); !strings.HasSuffix(got, "+self") {
		t.Fatalf("a fleet that stays away holds the control plane forever: %q", got)
	}
}

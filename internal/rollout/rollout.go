// Package rollout orders the fleet's grove updates: one worker first, then the others one at a
// time, each only after the control plane's test job (nomadprobe.Watch) has run on the one before,
// then GPU nodes and the control plane itself. A version that stops a worker from running jobs goes
// no further. On 2026-12-16 every machine installed one by itself within hours.
//
// It can only hold updates back. What a machine installs is still its own choice: the latest
// release, verified, and never an older one (internal/cli/self_update.go).
package rollout

import (
	"context"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/gm2211/grove/internal/install"
	"github.com/gm2211/grove/internal/nomadprobe"
	"github.com/gm2211/grove/internal/orchard"
	"github.com/gm2211/grove/internal/server"
)

const (
	// LookEvery is how often the latest release is looked up.
	LookEvery = 15 * time.Minute
	// TurnPatience is how long a worker may take to update once its turn has come (it waits for
	// its jobs, or its update fails) before the next one gets a turn too.
	TurnPatience = 6 * time.Hour
	// ReportGrace is how long after this control plane started a worker that hasn't reported its
	// grove yet is waited for.
	ReportGrace = 10 * time.Minute
)

// Rollout is the order of one fleet's updates. It keeps nothing on disk: a control plane that
// restarts halfway learns the workers' versions and runs its checks again.
type Rollout struct {
	// Latest looks up the latest release.
	Latest  func(ctx context.Context) (string, error)
	Workers func(ctx context.Context) ([]orchard.Worker, error)
	Report  func(worker string) (server.GroveReport, time.Time)
	Proof   func(worker, version string) nomadprobe.Proof
	// Own is the worker on the control plane's own machine, or "": it shares the control plane's
	// binary, so it goes last of the workers.
	Own string
	Now func() time.Time

	mu      sync.Mutex
	started time.Time
	looked  time.Time
	target  string
	turns   map[string]time.Time // workers whose turn for target has come, and when
	done    bool
	waiting string // what it last logged
}

func (r *Rollout) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

// Run ticks every interval until ctx is done.
func (r *Rollout) Run(ctx context.Context, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		r.Tick(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// Refresh looks up the latest release on the next tick.
func (r *Rollout) Refresh() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.looked = time.Time{}
}

// Allowed is the version machine may update to by itself, or "" while it must wait. Every machine
// that is not a worker with a turn (a GPU node) waits for the workers.
func (r *Rollout) Allowed(machine string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, turn := r.turns[machine]; turn || r.done {
		return r.target
	}
	return ""
}

// Hold says the control plane must not move to a newer grove yet.
func (r *Rollout) Hold() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return !r.done
}

// Tick looks up the latest release when due and gives the next worker its turn.
func (r *Rollout) Tick(ctx context.Context) {
	now := r.now()
	r.mu.Lock()
	if r.started.IsZero() {
		r.started = now
	}
	look := r.looked.IsZero() || now.Sub(r.looked) >= LookEvery
	r.mu.Unlock()
	if look {
		latest, err := r.Latest(ctx)
		r.mu.Lock()
		r.looked = now
		if err != nil {
			slog.Warn("rollout: cannot look up the latest grove", "err", err)
		} else if v := strings.TrimPrefix(latest, "v"); v != r.target {
			r.target, r.turns, r.done = v, map[string]time.Time{}, false
		}
		r.mu.Unlock()
	}
	workers, err := r.Workers(ctx)
	if err != nil {
		slog.Warn("rollout: cannot list the workers", "err", err)
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.target != "" {
		r.advance(workers, now)
	}
}

// advance walks the workers in order and stops at the first one that must come before the rest.
func (r *Rollout) advance(workers []orchard.Worker, now time.Time) {
	var names []string
	for _, w := range workers {
		if !w.Offline && !w.SchedulingPaused {
			names = append(names, w.Name)
		}
	}
	sort.Slice(names, func(i, j int) bool {
		if own := names[i] == r.Own; own != (names[j] == r.Own) {
			return !own
		}
		return names[i] < names[j]
	})
	for _, w := range workers { // any of them, even one that is away now
		if rep, _ := r.Report(w.Name); rep.Refused == r.target {
			r.turns, r.done = map[string]time.Time{}, false
			r.wait(w.Name, "went back from it; waiting for a newer release")
			return
		}
	}
	proven, broken := false, []string{} // broken: on the target, but ran no job before it either
	for _, name := range names {
		rep, at := r.Report(name)
		if at.IsZero() {
			if now.Sub(r.started) < ReportGrace {
				r.wait(name, "has not reported its grove yet")
				return
			}
			continue // a grove too old, or a credential too old, to report
		}
		if install.NewerVersion(r.target, rep.Version) {
			if rep.UpdateMode != server.UpdateModeAuto {
				continue // it never moves by itself
			}
			since, turn := r.turns[name]
			if !turn {
				since = now
				r.turns[name] = now
				slog.Info("rollout: a worker's turn to update", "worker", name, "from", rep.Version, "to", r.target)
			}
			if now.Sub(since) < TurnPatience {
				r.wait(name, "is updating")
				return
			}
			continue
		}
		switch p := r.Proof(name, rep.Version); {
		case p.Passed:
			proven = true
		case p.Broken:
			broken = append(broken, name)
		case p.Failing:
			r.wait(name, "runs no job since it updated; the rollout stops here")
			return
		default:
			r.wait(name, "is being checked")
			return
		}
	}
	if !proven && len(broken) > 0 {
		r.wait(strings.Join(broken, ", "), "ran no job before or after the update, so nothing proves it")
		return
	}
	if !r.done {
		slog.Info("rollout: every worker is through; the control plane may update", "version", r.target)
	}
	r.done, r.waiting = true, ""
}

func (r *Rollout) wait(worker, why string) {
	if r.done {
		return // a worker that came back late doesn't take the version away from the rest
	}
	if line := worker + " " + why; line != r.waiting {
		r.waiting = line
		slog.Info("rollout: waiting", "version", r.target, "worker", worker, "why", why)
	}
}

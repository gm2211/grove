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
	// lookedOK: a look-up has answered since this control plane started.
	lookedOK bool
	target   string
	turns    map[string]time.Time // workers whose turn for target has come, and when
	done     bool
	waiting  string // what it last logged

	// What the last tick saw, for Status: each worker's place, and why the release stopped.
	machines []server.RolloutMachine
	stopped  *server.RolloutStop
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
		r.lookedOK = r.lookedOK || err == nil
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
	seen := map[string]bool{}
	r.machines, r.stopped = nil, nil
	mark := func(name, state string, rep server.GroveReport) {
		seen[name] = true
		m := server.RolloutMachine{Name: name, Version: rep.Version, State: state, Own: name == r.Own}
		if state == server.RolloutUpdating || state == server.RolloutSlow {
			m.Since = r.turns[name]
		}
		r.machines = append(r.machines, m)
	}
	// Whatever the walk did not reach is queued behind where it stopped, or current already.
	defer func() {
		for _, name := range names {
			if seen[name] {
				continue
			}
			rep, at := r.Report(name)
			switch {
			case at.IsZero():
				mark(name, server.RolloutUnreported, rep)
			case install.NewerVersion(r.target, rep.Version) && rep.UpdateMode != server.UpdateModeAuto:
				mark(name, server.RolloutManual, rep)
			case install.NewerVersion(r.target, rep.Version):
				mark(name, server.RolloutQueued, rep)
			default:
				mark(name, server.RolloutChecking, rep)
			}
		}
		for _, w := range workers {
			if !seen[w.Name] {
				rep, _ := r.Report(w.Name)
				mark(w.Name, server.RolloutAway, rep)
			}
		}
	}()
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
			r.stopped = &server.RolloutStop{Version: r.target, Machine: w.Name, Reason: server.RolloutStopWentBack}
			mark(w.Name, server.RolloutWentBack, rep)
			r.wait(w.Name, "went back from it; waiting for a newer release")
			return
		}
	}
	if len(names) == 0 && len(workers) > 0 && now.Sub(r.started) < ReportGrace {
		// Right after this control plane restarts, Orchard can list every worker as away for a
		// moment. That is no fleet that is through: it would call the release done before any
		// worker was checked.
		r.wait("every worker", "is away; waiting for them to come back")
		return
	}
	proven, broken := false, []string{} // broken: on the target, but ran no job before it either
	for _, name := range names {
		rep, at := r.Report(name)
		if at.IsZero() {
			mark(name, server.RolloutUnreported, rep)
			if now.Sub(r.started) < ReportGrace {
				r.wait(name, "has not reported its grove yet")
				return
			}
			continue // a grove too old, or a credential too old, to report
		}
		if install.NewerVersion(r.target, rep.Version) {
			if rep.UpdateMode != server.UpdateModeAuto {
				mark(name, server.RolloutManual, rep)
				continue // it never moves by itself
			}
			since, turn := r.turns[name]
			if !turn {
				since = now
				r.turns[name] = now
				slog.Info("rollout: a worker's turn to update", "worker", name, "from", rep.Version, "to", r.target)
			}
			if now.Sub(since) < TurnPatience {
				mark(name, server.RolloutUpdating, rep)
				r.wait(name, "is updating")
				return
			}
			mark(name, server.RolloutSlow, rep)
			continue
		}
		switch p := r.Proof(name, rep.Version); {
		case p.Passed:
			proven = true
			mark(name, server.RolloutCurrent, rep)
		case p.Broken:
			broken = append(broken, name)
			mark(name, server.RolloutUnproven, rep)
		case p.Failing:
			mark(name, server.RolloutFailing, rep)
			r.stopped = &server.RolloutStop{Version: r.target, Machine: name, Reason: server.RolloutStopFailing}
			r.wait(name, "runs no job since it updated; the rollout stops here")
			return
		default:
			mark(name, server.RolloutChecking, rep)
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

// Status is where the target release is in the fleet's order, as the last tick saw it
// (GET /fleet/rollout).
func (r *Rollout) Status() server.RolloutStatus {
	r.mu.Lock()
	defer r.mu.Unlock()
	st := server.RolloutStatus{Ordered: true, Target: r.target, Done: r.done, Machines: []server.RolloutMachine{}}
	if r.lookedOK {
		st.LookedAt = r.looked
	}
	if !r.done {
		st.Waiting = r.waiting
	}
	if r.stopped != nil {
		stop := *r.stopped
		st.Stopped = &stop
	}
	st.Machines = append(st.Machines, r.machines...)
	return st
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

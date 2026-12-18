package nomadprobe

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/gm2211/grove/internal/fleet"
	"github.com/gm2211/grove/internal/orchard"
)

// Watch's timings.
const (
	// CheckEvery is how often a worker that passes is checked again.
	CheckEvery = 6 * time.Hour
	// CheckAfterUpdate is how long after a worker first reports a grove version it is checked:
	// time for its broker to restart.
	CheckAfterUpdate = 5 * time.Minute
	// CheckRetry is how soon a failed or refused check is repeated.
	CheckRetry = 10 * time.Minute
	// UnhealthyAfter is how long checks must keep failing before the worker is a problem. Booting
	// new VMs after an update takes well under this.
	UnhealthyAfter = 30 * time.Minute
)

// Watch has the control plane run the test job on every worker by itself: soon after the worker
// reports a new grove version, and every CheckEvery. On 2026-12-16 an update left every worker
// unable to run a VM, and only the jobs that never started showed it.
type Watch struct {
	Prober interface {
		Run(ctx context.Context, worker, id string) Result
	}
	// Workers lists the workers that should have VMs.
	Workers func(ctx context.Context) ([]orchard.Worker, error)
	// Version is the grove version a worker last reported, "" when unknown.
	Version func(worker string) string
	Now     func() time.Time

	mu     sync.Mutex
	checks map[string]*check
}

type check struct {
	version string
	due     time.Time
	failing time.Time // when the checks began to fail; zero while they pass
	detail  string
	passed  string // the grove version on which a check last passed
	// broken: checks were failing already when this version arrived, so they say nothing about it.
	broken bool
}

// Proof is what the checks say about a worker's grove version. Broken: they were failing before it
// got that version, so a failure is not the version's.
type Proof struct{ Passed, Failing, Broken bool }

// Proof is what is known about worker on version.
func (w *Watch) Proof(worker, version string) Proof {
	w.mu.Lock()
	defer w.mu.Unlock()
	c := w.checks[worker]
	if c == nil || c.version != version {
		return Proof{}
	}
	failing := !c.failing.IsZero()
	return Proof{Passed: c.passed == version && !failing, Failing: failing, Broken: failing && c.broken}
}

// Verdict is what a worker is told about the grove version it reports: VerdictPassed once a check
// passed on it, VerdictFailing once checks have failed for UnhealthyAfter that did not fail before
// it, or "".
func (w *Watch) Verdict(worker, version string) string {
	p := w.Proof(worker, version)
	w.mu.Lock()
	defer w.mu.Unlock()
	switch c := w.checks[worker]; {
	case p.Passed:
		return VerdictPassed
	case p.Failing && !p.Broken && c != nil && w.now().Sub(c.failing) >= UnhealthyAfter:
		return VerdictFailing
	}
	return ""
}

// Watch.Verdict's answers.
const (
	VerdictPassed  = "passed"
	VerdictFailing = "failing"
)

func (w *Watch) now() time.Time {
	if w.Now != nil {
		return w.Now()
	}
	return time.Now()
}

// Run ticks every interval until ctx is done.
func (w *Watch) Run(ctx context.Context, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		w.Tick(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// Tick checks every worker that is due, side by side, and returns when they have all answered.
func (w *Watch) Tick(ctx context.Context) {
	workers, err := w.Workers(ctx)
	if err != nil {
		slog.Warn("job check: cannot list the workers", "err", err)
		return
	}
	var wg sync.WaitGroup
	for _, name := range w.due(workers) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			w.record(name, w.Prober.Run(ctx, name, newID()))
		}()
	}
	wg.Wait()
}

// due updates what is known of workers and names those to check now. A worker that is offline or
// paused is left alone, and forgotten, so it starts afresh when it is back.
func (w *Watch) due(workers []orchard.Worker) []string {
	now := w.now()
	w.mu.Lock()
	defer w.mu.Unlock()
	old := w.checks
	w.checks = map[string]*check{}
	var out []string
	for _, wrk := range workers {
		if wrk.Offline || wrk.SchedulingPaused {
			continue
		}
		c := old[wrk.Name]
		if c == nil {
			c = &check{due: now.Add(CheckAfterUpdate)}
		}
		if v := w.Version(wrk.Name); v != "" && v != c.version {
			// The first report after this control plane started is no update, but costs one check.
			c.broken = !c.failing.IsZero()
			c.version, c.due = v, now.Add(CheckAfterUpdate)
		}
		w.checks[wrk.Name] = c
		if !now.Before(c.due) {
			out = append(out, wrk.Name)
		}
	}
	return out
}

func (w *Watch) record(worker string, res Result) {
	now := w.now()
	w.mu.Lock()
	defer w.mu.Unlock()
	c := w.checks[worker]
	if c == nil {
		return
	}
	detail, counts := failure(res)
	switch {
	case !counts:
		c.due = now.Add(CheckRetry)
	case detail == "":
		if !c.failing.IsZero() {
			slog.Info("job check: the worker runs jobs again", "worker", worker)
		}
		c.due, c.failing, c.detail = now.Add(CheckEvery), time.Time{}, ""
		c.passed, c.broken = c.version, false
	default:
		if c.failing.IsZero() {
			c.failing = now
		}
		c.due, c.detail = now.Add(CheckRetry), detail
		slog.Warn("job check: a test job did not run", "worker", worker, "grove", c.version, "why", detail)
	}
}

// failure says why res is a failure of the worker, or "" when it passed. counts is false when res
// says nothing about the worker: no test ran, or the control plane itself could not run one.
func failure(res Result) (detail string, counts bool) {
	if !res.Done || res.Refused {
		return "", false
	}
	if len(res.VMs) == 0 {
		switch res.Note {
		case noteNoVM:
			return "it has no running VM", true
		case noteUntested:
			return "", true
		}
		return "", false
	}
	var why []string
	for _, v := range res.Failed() {
		if strings.HasPrefix(v.Detail, noteNoNodes) {
			return "", false
		}
		why = append(why, v.VM+": "+v.Detail)
	}
	return strings.Join(why, "; "), true
}

// Problems lists the workers whose checks have failed for UnhealthyAfter or longer, by name.
func (w *Watch) Problems() []fleet.Problem {
	now := w.now()
	w.mu.Lock()
	defer w.mu.Unlock()
	var out []fleet.Problem
	for name, c := range w.checks {
		if c.failing.IsZero() || now.Sub(c.failing) < UnhealthyAfter {
			continue
		}
		out = append(out, fleet.Problem{
			Kind: fleet.ProblemJobCheckFailed, Worker: name, Since: c.failing, Grove: c.version,
			Detail: fmt.Sprintf("the control plane's test job has not run on this Mac since %s: %s",
				c.failing.UTC().Format(time.RFC3339), c.detail),
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Worker < out[j].Worker })
	return out
}

func newID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b) // never fails (crypto/rand)
	return hex.EncodeToString(b)
}

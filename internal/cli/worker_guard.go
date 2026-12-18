package cli

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/gm2211/grove/internal/install"
	"github.com/gm2211/grove/internal/nomadprobe"
	"github.com/gm2211/grove/internal/ownerkey"
	"github.com/gm2211/grove/internal/server"
)

// workerGuard keeps the last grove this worker ran jobs on, and goes back to it when the one it
// updated to runs none. The control plane says only whether its test job runs here; whether there
// is something to go back to, and what, is this machine's own record (install.GoBack). So the most
// a control plane that was taken over can do with it is one step back, once for each release.
type workerGuard struct {
	st      *selfUpdateState
	idle    func() bool
	keep    func(context.Context) error
	goBack  func(context.Context) (string, error)
	restart func()
	kept    bool
	over    bool // nothing to go back to: said once
	// obey checks an order passed on as the owner's and acts on it. It returns the release it
	// went to, or "" when it did nothing.
	obey func(context.Context, ownerkey.Signed) (string, error)
	said string // the last refusal logged
}

// heard records the control plane's word on this worker (BrokerEntriesResponse.JobCheck).
func (s *selfUpdateState) heard(jobCheck string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.jobCheck = jobCheck
}

// ordered records an order passed on as the fleet owner's.
func (s *selfUpdateState) ordered(order *ownerkey.Signed) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ownerOrder = order
}

// step acts on the last word heard. It returns whether the process is restarting.
func (g *workerGuard) step(ctx context.Context) bool {
	g.st.mu.Lock()
	word, order := g.st.jobCheck, g.st.ownerOrder
	g.st.mu.Unlock()
	if order != nil && g.obey != nil && g.idle() {
		to, err := g.obey(ctx, *order)
		if to != "" {
			slog.Warn("broker: went to an older grove on the owner's order", "from", Version, "to", to, "err", err)
			g.restart()
			return true
		}
		if err != nil && err.Error() != g.said {
			g.said = err.Error()
			slog.Warn("broker: not following an order passed on as the owner's", "err", err)
		}
	}
	switch {
	case word == nomadprobe.VerdictPassed && !g.kept:
		if err := g.keep(ctx); err != nil {
			slog.Warn("broker: this grove is not kept as one to go back to", "err", err)
			return false
		}
		g.kept = true
	case word == nomadprobe.VerdictFailing && !g.over && g.idle():
		old, err := g.goBack(ctx)
		if old == "" {
			g.over = errors.Is(err, install.ErrNothingToGoBackTo)
			slog.Warn("broker: no job runs here since the last update, and this worker can't go back", "running", Version, "err", err)
			return false
		}
		if err != nil {
			slog.Warn("broker: the worker install of the earlier grove failed; it runs again after the restart", "err", err)
		}
		slog.Warn("broker: no job ran here on this grove; went back", "from", Version, "to", old)
		g.restart()
		return true
	}
	return false
}

// runWorkerGuard steps a workerGuard every interval until ctx is done.
func runWorkerGuard(ctx context.Context, st *selfUpdateState, idle func() bool, interval time.Duration) {
	u, err := newUpdater()
	if err != nil {
		return
	}
	dir := install.WorkerGuardDir(u.dir)
	if v := install.RefusedVersion(dir); install.NewerVersion(v, Version) {
		st.update(func(r *server.GroveReport) { r.Refused = v })
	}
	if mode, _ := updateMode(u.exe, true); mode != server.UpdateModeAuto {
		return // Homebrew's, or not this user's to replace
	}
	g := &workerGuard{st: st, idle: idle, restart: restartSelf,
		keep: func(ctx context.Context) error { return install.KeepLastGood(ctx, u.runner, dir, u.exe, Version) },
		goBack: func(ctx context.Context) (string, error) {
			var log bytes.Buffer
			return u.goBack(ctx, &log)
		},
		obey: func(ctx context.Context, order ownerkey.Signed) (string, error) {
			var log bytes.Buffer
			return u.obeyOwner(ctx, order, time.Now(), &log)
		}}
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if g.step(ctx) {
				return
			}
		}
	}
}

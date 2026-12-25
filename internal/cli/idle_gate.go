package cli

import (
	"context"
	"log/slog"
	"time"
)

const (
	// busyRestartWait bounds how long an update waits for a busy Mac: as long as the fleet waits
	// before it replaces a busy VM. New jobs can't be kept off the Mac meanwhile.
	busyRestartWait = 2 * time.Hour
	// tailscaleBusyWait bounds how long a requested Tailscale update waits. Its restart drops the
	// tailnet under a job's VM for a moment, so it waits much longer, but not forever: a Mac that
	// is always busy still gets security fixes.
	tailscaleBusyWait = 24 * time.Hour
	// jobsAnswerTTL is how long the control plane's word on this Mac's jobs holds: a few broker
	// syncs. After it, an unreachable control plane says nothing.
	jobsAnswerTTL = 2 * time.Minute
)

// heardJobs records the control plane's word on whether a job runs on this Mac. An answer that
// doesn't say (nil: it can't tell just now, or is an older grove) leaves the last word standing
// until jobsAnswerTTL.
func (s *selfUpdateState) heardJobs(running *bool) {
	if running == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.jobs, s.jobsAt = running, time.Now()
}

func (s *selfUpdateState) jobsHere(now time.Time) (running, known bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.jobs == nil || now.Sub(s.jobsAt) >= jobsAnswerTTL {
		return false, false
	}
	return *s.jobs, true
}

// idleGate says when something this broker does on its own may restart things: once no job runs on
// this Mac. Each user of it has its own, and asks only while it has something to do.
type idleGate struct {
	st *selfUpdateState
	// unknown is the answer when the control plane doesn't say: no credential entries, so no job
	// is using one that a restart would drop.
	unknown func() bool
	// atMost is how long a busy Mac is waited for before going ahead anyway.
	atMost time.Duration
	now    func() time.Time
	since  time.Time // when this wait for a busy Mac began
}

func (g *idleGate) idle(context.Context) bool {
	now := g.now()
	running, known := g.st.jobsHere(now)
	switch {
	case !known:
		if !g.unknown() {
			return false
		}
	case running:
		if g.since.IsZero() {
			g.since = now
		}
		if now.Sub(g.since) < g.atMost {
			return false
		}
		slog.Warn("broker: jobs have run on this Mac for the whole wait; going ahead", "waited", g.atMost)
	}
	g.since = time.Time{}
	return true
}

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
	// jobsAnswerTTL is how long the control plane's word on this Mac's jobs holds: a few broker
	// syncs. After it, an unreachable control plane says nothing.
	jobsAnswerTTL = 2 * time.Minute
)

// heardJobs records the control plane's word on whether a job runs on this Mac; nil when it
// doesn't say (an older grove, or it can't tell).
func (s *selfUpdateState) heardJobs(running *bool) {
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
	// atMost, when set, is how long a busy Mac is waited for before going ahead anyway.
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
		if g.atMost == 0 || now.Sub(g.since) < g.atMost {
			return false
		}
		slog.Warn("broker: jobs have run on this Mac for the whole wait; going ahead", "waited", g.atMost)
	}
	g.since = time.Time{}
	return true
}

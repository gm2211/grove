package server

import (
	"net/http"
	"strings"
	"time"
)

// Rollout machine states, for GET /fleet/rollout. Each is one worker's place in the order
// internal/rollout walks: one worker first, then the others one at a time, then the control plane.
const (
	RolloutCurrent    = "current"    // already on the target, and its test job passed on it
	RolloutChecking   = "checking"   // on the target; waiting for its test job to pass
	RolloutUpdating   = "updating"   // its turn has come: it installs the target once its jobs finish
	RolloutQueued     = "queued"     // older than the target; its turn has not come yet
	RolloutFailing    = "failing"    // on the target, and no job runs on it since: the rollout stops here
	RolloutUnproven   = "unproven"   // on the target, but it ran no job before the update either (a locked keychain, say), so it proves nothing either way
	RolloutWentBack   = "went-back"  // it went back from the target by itself: no machine gets the target
	RolloutManual     = "manual"     // older than the target, and it never updates by itself (update.auto off, Homebrew, a dev build)
	RolloutUnreported = "unreported" // its grove has not said which version it runs
	RolloutAway       = "away"       // offline or paused, so it is left out of the order for now
	RolloutSlow       = "slow"       // its turn came more than TurnPatience ago and it is still older: the next one got a turn too
)

// Rollout stop reasons.
const (
	RolloutStopWentBack = "went-back" // a machine went back from the target
	RolloutStopFailing  = "failing"   // a machine on the target runs no job
)

// RolloutMachine is one machine's line in GET /fleet/rollout.
type RolloutMachine struct {
	Name    string `json:"name"`
	Version string `json:"version,omitempty"`
	State   string `json:"state"`
	// Since is when its turn came (updating, slow).
	Since time.Time `json:"since,omitzero"`
	// Own: the worker on the control plane's own machine, which goes last of the workers.
	Own bool `json:"own,omitempty"`
}

// RolloutStop says why a release goes no further.
type RolloutStop struct {
	Version string `json:"version"`
	Machine string `json:"machine"`
	Reason  string `json:"reason"`
}

// RolloutStatus is what GET /fleet/rollout answers: where the latest release is in the fleet's
// order. It names versions, machine names and states, never a credential.
type RolloutStatus struct {
	// Ordered is false when this control plane does not order updates (it runs no test jobs):
	// then every machine installs a new release by itself, and the rest of the answer is empty.
	Ordered bool `json:"ordered"`
	// Target is the latest release, the one being rolled out, or "" before it was first looked up.
	Target   string    `json:"target,omitempty"`
	LookedAt time.Time `json:"lookedAt,omitzero"`
	// Done: every worker is through, so the control plane and GPU nodes may update.
	Done bool `json:"done"`
	// Waiting is what the rollout waits for now, in words ("mac-1 is being checked").
	Waiting  string           `json:"waiting,omitempty"`
	Stopped  *RolloutStop     `json:"stopped,omitempty"`
	Machines []RolloutMachine `json:"machines"`
	// ControlPlane is this control plane's own line: it moves last.
	ControlPlane RolloutMachine `json:"controlPlane"`
}

// RolloutStatuser is the part of GroveRollout GET /fleet/rollout reads. A GroveRollout without
// it answers Ordered with no detail.
type RolloutStatuser interface {
	Status() RolloutStatus
}

func (s *Server) handleFleetRollout(w http.ResponseWriter, r *http.Request) {
	st := RolloutStatus{Machines: []RolloutMachine{}}
	if s.opts.Rollout != nil {
		st.Ordered = true
		if sr, ok := s.opts.Rollout.(RolloutStatuser); ok {
			st = sr.Status()
			st.Ordered = true
			if st.Machines == nil {
				st.Machines = []RolloutMachine{}
			}
		}
	}
	cp := RolloutMachine{Name: "control-plane", Version: s.opts.Version, State: RolloutCurrent}
	if s.opts.SelfUpdate != nil {
		if v := s.opts.SelfUpdate.Report().Version; v != "" {
			cp.Version = v
		}
	}
	switch target := strings.TrimPrefix(st.Target, "v"); {
	case target == "" || cp.Version == "":
		cp.State = RolloutUnreported
	case strings.TrimPrefix(cp.Version, "v") == target:
	case st.Done || !st.Ordered:
		cp.State = RolloutUpdating
	default:
		cp.State = RolloutQueued
	}
	st.ControlPlane = cp
	s.writeJSON(w, http.StatusOK, st)
}

package server

import (
	"net/http"
	"sync"
	"time"

	"github.com/gm2211/grove/internal/fleet"
)

// FleetReconcileStatus is a thread-safe snapshot of `grove serve`'s background fleet reconciler
// loop (see internal/cli/serve.go), published by that loop and read by GET /fleet/reconcile (and
// folded into GET /fleet's own response). A Server always owns one (see New) — a server with no
// fleet configured, or run with --no-fleet-reconcile, simply never calls SetEnabled/Report on it,
// so it reports the zero value: {enabled: false}.
type FleetReconcileStatus struct {
	mu sync.RWMutex

	enabled  bool
	interval time.Duration

	lastRunAt time.Time
	lastPlan  fleet.Plan
	lastErr   error

	// notJoined is why each VM may sit outside Nomad, as the last enrolment saw it
	// (fleet.EnrolState.NotJoinedReasons).
	notJoined map[string]string
	// notJoinedByWorker is each worker's own not-joined VMs, for its broker poll's answer.
	notJoinedByWorker map[string][]fleet.Problem
	// vmsByWorker is each worker's own VMs and whether each has a ready Nomad node.
	vmsByWorker map[string][]fleet.WorkerVM
}

// SetWorkerVMs records, after each tick, every worker's VMs with their Nomad readiness; the
// broker poll hands a worker only its own.
func (s *FleetReconcileStatus) SetWorkerVMs(by map[string][]fleet.WorkerVM) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.vmsByWorker = by
}

// WorkerVMsFor returns a copy of worker's VMs.
func (s *FleetReconcileStatus) WorkerVMsFor(worker string) []fleet.WorkerVM {
	if s == nil {
		return nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return append([]fleet.WorkerVM(nil), s.vmsByWorker[worker]...)
}

// SetNotJoinedByWorker records, after each tick, the not-joined problems per worker name; the
// broker poll hands a worker only its own.
func (s *FleetReconcileStatus) SetNotJoinedByWorker(by map[string][]fleet.Problem) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.notJoinedByWorker = by
}

// NotJoinedFor returns a copy of worker's not-joined problems.
func (s *FleetReconcileStatus) NotJoinedFor(worker string) []fleet.Problem {
	if s == nil {
		return nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return append([]fleet.Problem(nil), s.notJoinedByWorker[worker]...)
}

// SetNotJoinedReasons records, after each enrolment, why each VM may sit outside Nomad; the
// fleet view adds a not-joined VM's reason to its problem.
func (s *FleetReconcileStatus) SetNotJoinedReasons(reasons map[string]string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.notJoined = reasons
}

func (s *FleetReconcileStatus) notJoinedReason(vm string) string {
	if s == nil {
		return ""
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.notJoined[vm]
}

// SetEnabled records whether the fleet reconciler loop is running and, if so, its tick interval.
// Called once at `grove serve` startup.
func (s *FleetReconcileStatus) SetEnabled(enabled bool, interval time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.enabled = enabled
	s.interval = interval
}

// Report records the outcome of one reconcile tick: the plan that was computed (the zero Plan if
// planning itself failed before producing one) and any error from planning or applying it. Safe
// to call from the reconciler loop's own goroutine while handlers concurrently read snapshots.
func (s *FleetReconcileStatus) Report(plan fleet.Plan, err error, at time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lastRunAt = at
	s.lastPlan = plan
	s.lastErr = err
}

// imageMissing is the workers the last plan kept each pool off because they can't get its image.
func (s *FleetReconcileStatus) imageMissing() []fleet.ImageMissing {
	if s == nil {
		return nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return append([]fleet.ImageMissing(nil), s.lastPlan.ImageMissing...)
}

// FleetReconcilePlanNames is the create/delete VM names from the reconciler's most recent Plan —
// enough for an operator or the UI to see what happened without the full orchard.VMSpec payload.
type FleetReconcilePlanNames struct {
	Creates []string `json:"creates"`
	Deletes []string `json:"deletes"`
	// Waiting are the VMs to be replaced once the job they run is done.
	Waiting []string `json:"waiting,omitempty"`
}

// FleetReconcileResponse is the body of GET /fleet/reconcile.
type FleetReconcileResponse struct {
	LastRunAt time.Time               `json:"lastRunAt"`
	LastPlan  FleetReconcilePlanNames `json:"lastPlan"`
	LastError string                  `json:"lastError,omitempty"`
	Interval  string                  `json:"interval,omitempty"`
	Enabled   bool                    `json:"enabled"`
	// Fallbacks lists the pools running on their last good image because the one fleet.yaml
	// names can't be pulled (fleet.ImageHolds).
	Fallbacks []fleet.PlannedFallback `json:"fallbacks,omitempty"`
	// ImageMissing lists the Macs a pool stays off for now because they could not get its image.
	ImageMissing []fleet.ImageMissing `json:"imageMissing,omitempty"`
}

// FleetReconcileSummary is the subset of FleetReconcileResponse folded into GET /fleet's own
// response, under "reconcile" — just enough for the Fleet page to show "last reconcile: …"
// without a second request.
type FleetReconcileSummary struct {
	LastRunAt time.Time `json:"lastRunAt"`
	Enabled   bool      `json:"enabled"`
	LastError string    `json:"lastError,omitempty"`
}

func planNames(p fleet.Plan) FleetReconcilePlanNames {
	creates := make([]string, 0, len(p.Creates))
	for _, c := range p.Creates {
		creates = append(creates, c.Spec.Name)
	}
	deletes := make([]string, 0, len(p.Deletes))
	for _, d := range p.Deletes {
		deletes = append(deletes, d.Name)
	}
	var waiting []string
	for _, w := range p.Waiting {
		waiting = append(waiting, w.Name)
	}
	return FleetReconcilePlanNames{Creates: creates, Deletes: deletes, Waiting: waiting}
}

func (s *FleetReconcileStatus) response() FleetReconcileResponse {
	s.mu.RLock()
	defer s.mu.RUnlock()

	resp := FleetReconcileResponse{
		LastRunAt:    s.lastRunAt,
		LastPlan:     planNames(s.lastPlan),
		Enabled:      s.enabled,
		Fallbacks:    s.lastPlan.Fallbacks,
		ImageMissing: s.lastPlan.ImageMissing,
	}
	if s.interval > 0 {
		resp.Interval = s.interval.String()
	}
	if s.lastErr != nil {
		resp.LastError = s.lastErr.Error()
	}
	return resp
}

func (s *FleetReconcileStatus) summary() FleetReconcileSummary {
	s.mu.RLock()
	defer s.mu.RUnlock()

	sum := FleetReconcileSummary{LastRunAt: s.lastRunAt, Enabled: s.enabled}
	if s.lastErr != nil {
		sum.LastError = s.lastErr.Error()
	}
	return sum
}

func (s *Server) handleFleetReconcile(w http.ResponseWriter, r *http.Request) {
	s.writeJSON(w, http.StatusOK, s.fleetReconcile.response())
}

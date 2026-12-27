package server

import (
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/gm2211/grove/internal/dispatch"
	"github.com/gm2211/grove/internal/fleet"
	"github.com/gm2211/grove/internal/nomad"
	"github.com/gm2211/grove/internal/orchard"
	"github.com/gm2211/grove/internal/snooze"
)

// Capacity is a normalised resource capacity for a FleetEntry.
type Capacity struct {
	CPU       uint64 `json:"cpu,omitempty"`
	MemoryMiB uint64 `json:"memoryMiB,omitempty"`
	VMSlots   int    `json:"vmSlots,omitempty"`
}

// FleetEntry is one normalised row of GET /fleet, whichever of the three sources it came from.
type FleetEntry struct {
	Name string `json:"name"`
	Kind string `json:"kind"` // worker | vm | node
	Host string `json:"host,omitempty"`
	// Pool is set for vm entries: which fleet.yaml pool the VM belongs to, derived from its name
	// (orchard.VM no longer carries a usable "pool" label — see internal/fleet.PoolAndHost and
	// fleet.Pool.Labels' doc comment for why).
	Pool     string            `json:"pool,omitempty"`
	Arch     string            `json:"arch,omitempty"`
	Online   bool              `json:"online"`
	Cordoned bool              `json:"cordoned"`
	Status   string            `json:"status,omitempty"`
	Capacity Capacity          `json:"capacity"`
	Running  int               `json:"running"`
	Labels   map[string]string `json:"labels,omitempty"`
	// SnoozedUntil, SnoozeMode and PauseReasons are set on worker entries: the owner's active
	// snooze, and every reason (snooze, health, operator) the worker is paused for.
	SnoozedUntil *time.Time `json:"snoozedUntil,omitempty"`
	SnoozeMode   string     `json:"snoozeMode,omitempty"`
	PauseReasons []string   `json:"pauseReasons,omitempty"`
	// Grove is set on worker entries: the grove its broker last reported, and any update an
	// operator asked of it (handlers_update.go).
	Grove *WorkerGrove `json:"grove,omitempty"`
	// Overloaded is set on worker entries while grove holds back from the Mac for its load.
	Overloaded *fleet.Overload `json:"overloaded,omitempty"`
	// Tailscale is set on worker entries: the Tailscale its Mac runs, the latest release, and any
	// update an operator asked of it (handlers_tailscale.go).
	Tailscale *WorkerTailscale `json:"tailscale,omitempty"`
	// SSH is set on worker entries the control plane has tried `tailscale ssh` to: the latest
	// verdict (handlers_broker_ssh.go). Absent until a worker has asked for the test.
	SSH *WorkerSSH `json:"ssh,omitempty"`
	Raw any        `json:"raw"`
}

// FleetResponse is the body of GET /fleet.
type FleetResponse struct {
	Workers   []FleetEntry          `json:"workers"`
	VMs       []FleetEntry          `json:"vms"`
	Nodes     []FleetEntry          `json:"nodes"`
	FetchedAt time.Time             `json:"fetchedAt"`
	Totals    FleetTotals           `json:"totals"`
	Reconcile FleetReconcileSummary `json:"reconcile"`
	// Problems are the VMs that can't take jobs, and why (fleet.Problems): boot loops, locked
	// keychains, failures, VMs that never joined Nomad. Empty, never null, when all is well.
	Problems []fleet.Problem `json:"problems"`
	// ControlPlane is the grove `grove serve` runs and how its own self-update is doing.
	ControlPlane GroveReport `json:"controlPlane"`
	// ControlPlaneTailscale is the Tailscale of the machine `grove serve` runs on; nil when it
	// doesn't report one.
	ControlPlaneTailscale *ControlPlaneTailscale `json:"controlPlaneTailscale,omitempty"`
	// ServingSince is when this control plane's server started. A worker's grove version is known
	// only from its broker's polls (every 30 s), so right after a restart it is unknown for all.
	ServingSince time.Time `json:"servingSince,omitzero"`
}

// FleetTotals is a set of at-a-glance counts derived from the same fleet snapshot as
// Workers/VMs/Nodes, so a UI/caller doesn't have to recompute them client-side.
type FleetTotals struct {
	WorkersOnline   int `json:"workersOnline"`
	WorkersCordoned int `json:"workersCordoned"`
	WorkersSnoozed  int `json:"workersSnoozed"`
	VMsRunning      int `json:"vmsRunning"`
	NodesReady      int `json:"nodesReady"`
	NodesDraining   int `json:"nodesDraining"`
	JobsRunning     int `json:"jobsRunning"`
	JobsPending     int `json:"jobsPending"`
}

func (s *Server) handleFleet(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	var (
		workers          []orchard.Worker
		vms              []orchard.VM
		nodes            []nomad.Node
		jobs             []dispatch.Job
		wErr, vErr, nErr error
		jErr             error
	)
	var wg sync.WaitGroup
	wg.Add(4)
	go func() { defer wg.Done(); workers, wErr = s.orchard.ListWorkers(ctx) }()
	go func() { defer wg.Done(); vms, vErr = s.orchard.ListVMs(ctx) }()
	go func() { defer wg.Done(); nodes, nErr = s.nomad.ListNodes(ctx) }()
	go func() { defer wg.Done(); jobs, jErr = s.dispatch.List(ctx) }()
	wg.Wait()

	if wErr != nil {
		s.writeError(w, http.StatusBadGateway, wErr)
		return
	}
	if vErr != nil {
		s.writeError(w, http.StatusBadGateway, vErr)
		return
	}
	if nErr != nil {
		s.writeError(w, http.StatusBadGateway, nErr)
		return
	}
	if jErr != nil {
		// Jobs are supplementary to /fleet's core payload (workers/vms/nodes) — don't fail the
		// whole response over it, just leave the jobs-derived totals at zero.
		s.log.Warn("fleet: listing jobs for totals failed", "err", jErr)
		jobs = nil
	}

	runningByWorker := map[string]int{}
	for _, v := range vms {
		if v.Status == "running" {
			runningByWorker[v.Worker]++
		}
	}

	resp := FleetResponse{
		Workers: make([]FleetEntry, 0, len(workers)),
		VMs:     make([]FleetEntry, 0, len(vms)),
		Nodes:   make([]FleetEntry, 0, len(nodes)),
	}
	now := time.Now()
	operator := principalHasScope(principalFromContext(ctx), ScopeOperator)
	snoozed := map[string]bool{}
	for _, wrk := range workers {
		entry := normalizeWorker(wrk, runningByWorker[wrk.Name])
		if e := s.opts.Pauses.Get(wrk.Name); e.Snooze != nil || e.Health != nil || e.Operator != nil {
			applyPauses(&entry, e, now)
		}
		entry.Grove = s.workerGroves.status(wrk.Name)
		if entry.Grove != nil && !operator {
			// The one free-text field a worker writes. Its operator needs it to fix the worker;
			// nobody else should read a worker's words in the control plane's voice.
			entry.Grove.UpdateError = ""
			entry.Grove.OtherSites = nil
		}
		entry.Tailscale = s.workerTailscales.status(wrk.Name)
		if entry.Tailscale != nil && !operator {
			entry.Tailscale.UpdateError, entry.Tailscale.UpdateBlocked = "", ""
		}
		entry.SSH = s.workerSSH(wrk.Name, operator)
		if o, ok := s.opts.HostLoads.Overloaded(wrk.Name); ok && !wrk.Offline {
			entry.Overloaded = &o
			if entry.Status == "online" {
				entry.Status = "overloaded"
			}
		}
		if entry.SnoozedUntil != nil {
			resp.Totals.WorkersSnoozed++
			snoozed[wrk.Name] = true
		}
		resp.Workers = append(resp.Workers, entry)
	}
	for _, v := range vms {
		resp.VMs = append(resp.VMs, normalizeVM(v))
	}
	for _, n := range nodes {
		resp.Nodes = append(resp.Nodes, normalizeNode(n))
	}

	resp.FetchedAt = time.Now().UTC()
	for _, wrk := range workers {
		if !wrk.Offline {
			resp.Totals.WorkersOnline++
		}
		if wrk.SchedulingPaused {
			resp.Totals.WorkersCordoned++
		}
	}
	for _, v := range vms {
		if v.Status == "running" {
			resp.Totals.VMsRunning++
		}
	}
	for _, n := range nodes {
		if n.Status == "ready" {
			resp.Totals.NodesReady++
		}
		if n.Drain {
			resp.Totals.NodesDraining++
		}
	}
	for _, j := range jobs {
		switch j.Status {
		case dispatch.StatusRunning:
			resp.Totals.JobsRunning++
		case dispatch.StatusPending:
			resp.Totals.JobsPending++
		}
	}

	resp.Reconcile = s.fleetReconcile.summary()
	resp.ControlPlane = GroveReport{Version: s.opts.Version}
	if s.opts.SelfUpdate != nil {
		resp.ControlPlane = s.opts.SelfUpdate.Report()
	}
	resp.ControlPlaneTailscale = s.controlPlaneTailscale()
	resp.ServingSince = s.startedAt
	if resp.ControlPlaneTailscale != nil && !operator {
		resp.ControlPlaneTailscale.UpdateError, resp.ControlPlaneTailscale.UpdateBlocked = "", ""
	}
	missing := s.fleetReconcile.imageMissing()
	for i := range resp.Workers {
		c := &resp.Workers[i].Capacity
		c.VMSlots = fleet.UsableSlots(resp.Workers[i].Name, c.VMSlots, missing, vms)
	}
	resp.Problems = append(fleet.Problems(vms, nodes, now), fleet.HeldProblems(missing, vms)...)
	resp.Problems = append(resp.Problems,
		fleet.WorkerProblems(workers, func(name string) bool { return snoozed[name] }, now)...)
	for _, e := range resp.Workers {
		if e.Overloaded != nil && !e.Cordoned {
			resp.Problems = append(resp.Problems, fleet.OverloadProblem(e.Name, *e.Overloaded))
		}
	}
	// A VM deleted under a live allocation (fleet.RemoveVM's tripwire): grove's busy view was wrong.
	resp.Problems = append(resp.Problems, fleet.TripwireProblems(now)...)
	// A worker whose broker says its keychain is locked, unless one of its VMs already says so.
	unlockListed := map[string]bool{}
	for _, p := range resp.Problems {
		if p.Kind == fleet.ProblemNeedsUnlock {
			unlockListed[p.Worker] = true
		}
	}
	for _, wrk := range workers {
		if g := s.workerGroves.status(wrk.Name); g != nil && !wrk.Offline && !unlockListed[wrk.Name] {
			if p, ok := fleet.KeychainProblem(wrk.Name, g.Keychain); ok {
				resp.Problems = append(resp.Problems, p)
			}
		}
	}
	for _, wrk := range workers {
		g := s.workerGroves.status(wrk.Name)
		if g == nil || g.Refused == "" {
			continue
		}
		resp.Problems = append(resp.Problems, fleet.Problem{Kind: fleet.ProblemWentBack, Worker: wrk.Name, Grove: g.Version,
			Detail: "no job ran on grove " + g.Refused + " here, so this Mac went back to " + g.Version + "; no other machine gets " + g.Refused + ", and all wait for a newer release"})
	}
	if s.opts.JobChecks != nil {
		// A worker whose problem is listed already says why no job runs there.
		listed := map[string]bool{}
		for _, p := range resp.Problems {
			listed[p.Worker] = true
		}
		for _, p := range s.opts.JobChecks() {
			if !listed[p.Worker] && !snoozed[p.Worker] {
				resp.Problems = append(resp.Problems, p)
			}
		}
	}
	if resp.Problems == nil {
		resp.Problems = []fleet.Problem{}
	}
	online := map[string]bool{}
	for _, wrk := range workers {
		online[wrk.Name] = !wrk.Offline
	}
	for i := range resp.Problems {
		p := &resp.Problems[i]
		if p.Kind == fleet.ProblemNotJoined {
			if why := s.fleetReconcile.notJoinedReason(p.VM); why != "" {
				p.Detail += "; " + why
				p.Reason = why
			}
			if online[p.Worker] {
				ver := ""
				if g := s.workerGroves.status(p.Worker); g != nil {
					ver = g.Version
				}
				p.Grove, p.Fix = ver, fleet.NotJoinedFix(ver)
			}
		}
		if g := s.workerGroves.status(p.Worker); g != nil && p.Worker != "" && g.Account != "" {
			p.Account = g.Account
			p.Detail = strings.Replace(p.Detail, "the worker user on "+p.Worker, "the account "+g.Account+" on "+p.Worker, 1)
		}
	}

	s.writeJSON(w, http.StatusOK, resp)
}

func normalizeWorker(wrk orchard.Worker, running int) FleetEntry {
	status := "online"
	switch {
	case wrk.Offline:
		status = "offline"
	case wrk.SchedulingPaused:
		status = "paused"
	}
	return FleetEntry{
		Name:     wrk.Name,
		Kind:     "worker",
		Host:     wrk.Name,
		Arch:     wrk.Arch,
		Online:   !wrk.Offline,
		Cordoned: wrk.SchedulingPaused,
		Status:   status,
		Capacity: Capacity{
			CPU:       wrk.Resources["logical-cores"],
			MemoryMiB: wrk.Resources["memory-mib"],
			VMSlots:   int(wrk.Resources["org.cirruslabs.tart-vms"]),
		},
		Running: running,
		Labels:  wrk.Labels,
		Raw:     wrk,
	}
}

// applyPauses adds a worker's recorded pause reasons to its entry. An active snooze shows the
// worker as "snoozed" (unless it is offline).
func applyPauses(entry *FleetEntry, e snooze.Entry, now time.Time) {
	entry.PauseReasons = e.Reasons(now)
	if e.Active(now) {
		until := e.Snooze.Until
		entry.SnoozedUntil = &until
		entry.SnoozeMode = string(e.Snooze.Mode)
		if entry.Status != "offline" {
			entry.Status = "snoozed"
		}
	}
}

func normalizeVM(v orchard.VM) FleetEntry {
	running := 0
	if v.Status == "running" {
		running = 1
	}

	pool, host := fleet.PoolAndHost(v)

	// The guest startup script embeds secrets — an isolated pool's Tailscale auth key, a pool's
	// own setup commands — and GET /fleet is read scope. Nothing outside the reconciler (which
	// reads orchard.VM directly, never this API) needs either script, so drop both from Raw for
	// every caller, operator included.
	v.StartupScript = ""
	v.ShutdownScript = ""

	return FleetEntry{
		Name:   v.Name,
		Kind:   "vm",
		Host:   host,
		Pool:   pool,
		Online: v.Status == "running",
		Status: v.Status,
		Capacity: Capacity{
			CPU:       v.CPU,
			MemoryMiB: v.Memory,
		},
		Running: running,
		Labels:  v.Labels,
		Raw:     v,
	}
}

func normalizeNode(n nomad.Node) FleetEntry {
	return FleetEntry{
		Name:     n.Name,
		Kind:     "node",
		Host:     n.Meta["host"],
		Arch:     n.Attributes["cpu.arch"],
		Online:   n.Status == "ready",
		Cordoned: n.Drain || n.Eligibility == "ineligible",
		Status:   n.Status,
		Capacity: Capacity{
			MemoryMiB: uint64(n.MemoryMiB),
		},
		Running: n.RunningAllocs,
		Labels:  n.Meta,
		Raw:     n,
	}
}

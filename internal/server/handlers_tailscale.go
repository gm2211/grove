package server

import (
	"net/http"
	"strings"
	"sync"
	"time"
)

// Updating Tailscale on the fleet's machines from the control plane, the way grove updates itself
// (handlers_update.go), over the same channel: each worker's broker reports its Mac's Tailscale on
// its GET /broker/entries poll (TailscaleReport, as request headers), and the answer tells it when
// an operator asked for an update (BrokerEntriesResponse.UpdateTailscale). No new route for a
// broker credential (spec S5).
//
//	POST /workers/{name}/tailscale/update   operator scope: update that worker's Mac's Tailscale
//	POST /fleet/tailscale/update            operator scope: every worker, and the control plane
//
// A request names no version, URL or package. The machine updates its own Tailscale, as root only
// through its root helper (internal/install/roothelperv3.go), from what the helper finds on disk:
// the standalone app gets the newest pkg from pkgs.tailscale.com, accepted only when Apple's
// pkgutil says Tailscale Inc. signed it and Apple notarized it; Homebrew's tailscaled gets `brew
// upgrade` as the prefix's owner and a restart, with the old version kept to go back to. Never a
// downgrade, and never while a job is using the worker's broker: restarting tailscaled drops the
// tailnet for a moment. The update runs on the machine itself, so a tailnet that drops meanwhile
// strands nothing; the next poll reports the result.

// Tailscale report headers, sent by a worker's broker on GET /broker/entries. Versions, names and
// states, never a secret.
const (
	TailscaleVariantHeader      = "Tailscale-Variant"
	TailscaleVersionHeader      = "Tailscale-Version"
	TailscaleInstalledHeader    = "Tailscale-Installed"
	TailscaleLatestHeader       = "Tailscale-Latest"
	TailscaleNodeHeader         = "Tailscale-Node"
	TailscaleStateHeader        = "Tailscale-State"
	TailscaleAutoUpdateHeader   = "Tailscale-Auto-Update"
	TailscaleBlockedHeader      = "Tailscale-Update-Blocked"
	TailscaleUpdateStateHeader  = "Tailscale-Update-State"
	TailscaleUpdateErrorHeader  = "Tailscale-Update-Error"
	TailscaleUpdatedHeader      = "Tailscale-Update-Checked"
	TailscaleUpdateResultHeader = "Tailscale-Update-Result"
)

// TailscaleReport is what a machine says about its Tailscale: the worker's broker on each sync,
// and `grove serve` for the control plane.
type TailscaleReport struct {
	// Variant is standalone, appstore, homebrew, linux or other (install.Tailscale*).
	Variant string `json:"variant,omitempty"`
	// Version is the release the running tailscaled reports.
	Version string `json:"version,omitempty"`
	// Installed is a newer release on disk that is not running yet (the app not relaunched).
	Installed string `json:"installed,omitempty"`
	// Latest is the latest stable release, from pkgs.tailscale.com.
	Latest string `json:"latest,omitempty"`
	// Node is the machine's MagicDNS name.
	Node string `json:"node,omitempty"`
	// BackendState is tailscaled's (Running, NeedsLogin, Stopped, ...).
	BackendState string `json:"backendState,omitempty"`
	// AutoUpdate is Tailscale's own auto-update preference: on, off, or "" when unknown.
	AutoUpdate string `json:"autoUpdate,omitempty"`
	// UpdateBlocked says why grove can't update this machine's Tailscale; "" when it can.
	UpdateBlocked string `json:"updateBlocked,omitempty"`
	UpdateState   string `json:"updateState,omitempty"` // the Update* states of handlers_update.go
	UpdateError   string `json:"updateError,omitempty"`
	// UpdateResult is the last finished update, in words ("1.106.4 -> 1.106.5").
	UpdateResult string `json:"updateResult,omitempty"`
	// CheckedAt is when the last requested update finished.
	CheckedAt time.Time `json:"checkedAt,omitzero"`
}

// UpdateAvailable says whether a newer Tailscale than the running one is published.
func (r TailscaleReport) UpdateAvailable() bool {
	return r.Latest != "" && r.Version != "" && newerRelease(r.Latest, r.Version)
}

// newerRelease compares two a.b.c versions; false when either isn't one.
func newerRelease(a, b string) bool {
	pa, oka := splitRelease(a)
	pb, okb := splitRelease(b)
	if !oka || !okb {
		return false
	}
	for i := range pa {
		if pa[i] != pb[i] {
			return pa[i] > pb[i]
		}
	}
	return false
}

func splitRelease(v string) ([3]int, bool) {
	var out [3]int
	parts := strings.Split(v, ".")
	if len(parts) != 3 {
		return out, false
	}
	for i, p := range parts {
		if p == "" || len(p) > 6 {
			return out, false
		}
		n := 0
		for _, c := range p {
			if c < '0' || c > '9' {
				return out, false
			}
			n = n*10 + int(c-'0')
		}
		out[i] = n
	}
	return out, true
}

// SetHeaders writes r into h as the report headers.
func (r TailscaleReport) SetHeaders(h http.Header) {
	set := func(k, v string) {
		if v = cleanReportField(v); v != "" {
			h.Set(k, v)
		}
	}
	set(TailscaleVariantHeader, r.Variant)
	set(TailscaleVersionHeader, r.Version)
	set(TailscaleInstalledHeader, r.Installed)
	set(TailscaleLatestHeader, r.Latest)
	set(TailscaleNodeHeader, r.Node)
	set(TailscaleStateHeader, r.BackendState)
	set(TailscaleAutoUpdateHeader, r.AutoUpdate)
	set(TailscaleBlockedHeader, r.UpdateBlocked)
	set(TailscaleUpdateStateHeader, r.UpdateState)
	set(TailscaleUpdateErrorHeader, r.UpdateError)
	set(TailscaleUpdateResultHeader, r.UpdateResult)
	if !r.CheckedAt.IsZero() {
		h.Set(TailscaleUpdatedHeader, r.CheckedAt.UTC().Format(time.RFC3339))
	}
}

// ParseTailscaleReport reads the report headers; ok is false when there is none (an older grove,
// or a machine whose Tailscale grove can't find, which still sends its variant).
func ParseTailscaleReport(h http.Header) (TailscaleReport, bool) {
	r := TailscaleReport{
		Variant:       cleanReportField(h.Get(TailscaleVariantHeader)),
		Version:       cleanReportField(h.Get(TailscaleVersionHeader)),
		Installed:     cleanReportField(h.Get(TailscaleInstalledHeader)),
		Latest:        cleanReportField(h.Get(TailscaleLatestHeader)),
		Node:          cleanReportField(h.Get(TailscaleNodeHeader)),
		BackendState:  cleanReportField(h.Get(TailscaleStateHeader)),
		AutoUpdate:    cleanReportField(h.Get(TailscaleAutoUpdateHeader)),
		UpdateBlocked: cleanReportField(h.Get(TailscaleBlockedHeader)),
		UpdateState:   cleanReportField(h.Get(TailscaleUpdateStateHeader)),
		UpdateError:   cleanReportField(h.Get(TailscaleUpdateErrorHeader)),
		UpdateResult:  cleanReportField(h.Get(TailscaleUpdateResultHeader)),
	}
	if t, err := time.Parse(time.RFC3339, h.Get(TailscaleUpdatedHeader)); err == nil {
		r.CheckedAt = t.UTC()
	}
	return r, r.Variant != "" || r.Version != ""
}

// TailscaleUpdater is `grove serve`'s own Tailscale reporter and updater, for the control plane's
// line in GET /fleet and for POST /fleet/tailscale/update.
type TailscaleUpdater interface {
	Report() TailscaleReport
	Request()
}

// WorkerTailscale is the tailscale line of a worker's GET /fleet entry.
type WorkerTailscale struct {
	TailscaleReport
	ReportedAt      time.Time `json:"reportedAt,omitzero"`
	UpdateAvailable bool      `json:"updateAvailable,omitempty"`
	UpdateRequested bool      `json:"updateRequested,omitempty"`
	RequestedAt     time.Time `json:"requestedAt,omitzero"`
}

type workerTailscaleEntry struct {
	report           TailscaleReport
	reportedAt       time.Time
	requestedAt      time.Time
	versionAtRequest string
}

// workerTailscales holds each worker's last Tailscale report and pending update request, in
// memory, like workerGroves.
type workerTailscales struct {
	mu  sync.Mutex
	m   map[string]*workerTailscaleEntry
	now func() time.Time
}

func (g *workerTailscales) clock() time.Time {
	if g.now != nil {
		return g.now()
	}
	return time.Now()
}

func (g *workerTailscales) entry(worker string) *workerTailscaleEntry {
	if g.m == nil {
		g.m = map[string]*workerTailscaleEntry{}
	}
	e := g.m[worker]
	if e == nil {
		e = &workerTailscaleEntry{}
		g.m[worker] = e
	}
	return e
}

// settleLocked drops a request the worker answered (an update finished after it was made, or it
// runs another version than when it was made) or that expired.
func (g *workerTailscales) settleLocked(e *workerTailscaleEntry, now time.Time) {
	if e.requestedAt.IsZero() {
		return
	}
	answered := e.report.CheckedAt.After(e.requestedAt) ||
		(e.versionAtRequest != "" && e.report.Version != "" && e.report.Version != e.versionAtRequest)
	if answered || now.Sub(e.requestedAt) > updateRequestTTL {
		e.requestedAt, e.versionAtRequest = time.Time{}, ""
	}
}

func (g *workerTailscales) observe(worker string, r TailscaleReport) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	now := g.clock()
	e := g.entry(worker)
	e.report, e.reportedAt = r, now
	g.settleLocked(e, now)
	return !e.requestedAt.IsZero()
}

func (g *workerTailscales) request(worker string) time.Time {
	g.mu.Lock()
	defer g.mu.Unlock()
	now := g.clock()
	e := g.entry(worker)
	e.requestedAt, e.versionAtRequest = now, e.report.Version
	return now
}

func (g *workerTailscales) status(worker string) *WorkerTailscale {
	g.mu.Lock()
	defer g.mu.Unlock()
	e := g.m[worker]
	if e == nil {
		return nil
	}
	g.settleLocked(e, g.clock())
	return &WorkerTailscale{
		TailscaleReport: e.report,
		ReportedAt:      e.reportedAt,
		UpdateAvailable: e.report.UpdateAvailable(),
		UpdateRequested: !e.requestedAt.IsZero(),
		RequestedAt:     e.requestedAt,
	}
}

// workerOnNode is a worker whose Mac's Tailscale node is node, or "".
func (g *workerTailscales) workerOnNode(node string) string {
	if node == "" {
		return ""
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	best := ""
	for name, e := range g.m {
		if strings.EqualFold(e.report.Node, node) && (best == "" || name < best) {
			best = name
		}
	}
	return best
}

func (s *Server) observeTailscaleReport(r *http.Request, worker string) bool {
	rep, ok := ParseTailscaleReport(r.Header)
	if !ok {
		return false
	}
	return s.workerTailscales.observe(worker, rep)
}

// ControlPlaneTailscale is the control plane's tailscale line in GET /fleet.
type ControlPlaneTailscale struct {
	TailscaleReport
	UpdateAvailable bool `json:"updateAvailable,omitempty"`
	// SameMachineAs names the worker that runs on the control plane's own Mac (the same Tailscale
	// node): its update is that worker's, and the control plane asks it instead.
	SameMachineAs string `json:"sameMachineAs,omitempty"`
}

func (s *Server) controlPlaneTailscale() *ControlPlaneTailscale {
	if s.opts.TailscaleUpdate == nil {
		return nil
	}
	rep := s.opts.TailscaleUpdate.Report()
	return &ControlPlaneTailscale{
		TailscaleReport: rep,
		UpdateAvailable: rep.UpdateAvailable(),
		SameMachineAs:   s.workerTailscales.workerOnNode(rep.Node),
	}
}

// TailscaleUpdateResponse is what POST /workers/{name}/tailscale/update answers, and one row of
// POST /fleet/tailscale/update's.
type TailscaleUpdateResponse struct {
	Worker      string    `json:"worker"`
	Requested   bool      `json:"requested"`
	RequestedAt time.Time `json:"requestedAt,omitzero"`
	Version     string    `json:"version,omitempty"`
	Latest      string    `json:"latest,omitempty"`
	// Note says what will happen, or why nothing will.
	Note string `json:"note,omitempty"`
}

// FleetTailscaleUpdateResponse is what POST /fleet/tailscale/update answers.
type FleetTailscaleUpdateResponse struct {
	Workers []TailscaleUpdateResponse `json:"workers"`
	// ControlPlane says whether the control plane's own Tailscale was asked; ControlPlaneNote why
	// not, or that its Mac's worker does it.
	ControlPlane     bool   `json:"controlPlane"`
	ControlPlaneNote string `json:"controlPlaneNote,omitempty"`
}

func (s *Server) requestWorkerTailscaleUpdate(name string) (TailscaleUpdateResponse, int, string) {
	if s.workerBrokerUnbound(name) {
		return TailscaleUpdateResponse{}, http.StatusConflict, "this worker's broker credential was issued before credentials were bound to their machine, so it is not told to update; run `grove setup` on that Mac once"
	}
	resp := TailscaleUpdateResponse{Worker: name}
	st := s.workerTailscales.status(name)
	switch {
	case st == nil || st.ReportedAt.IsZero():
		at := s.workerTailscales.request(name)
		resp.Requested, resp.RequestedAt = true, at
		resp.Note = "this worker has not reported its Tailscale yet (its grove predates Tailscale updates, or its broker is not running); it updates on its next poll if it can"
		return resp, http.StatusAccepted, ""
	case st.UpdateBlocked != "":
		resp.Version, resp.Latest = st.Version, st.Latest
		resp.Note = "not asked: " + st.UpdateBlocked
		return resp, http.StatusOK, ""
	}
	at := s.workerTailscales.request(name)
	resp.Requested, resp.RequestedAt = true, at
	resp.Version, resp.Latest = st.Version, st.Latest
	if st.Latest != "" && st.Version != "" && !st.UpdateAvailable {
		resp.Note = "it runs the latest Tailscale (" + st.Version + "); it checks again and reports"
	} else {
		resp.Note = "its root helper installs the latest Tailscale once no job is running there (within minutes); tailscaled restarts, so the Mac drops off the tailnet for a moment and comes back by itself"
	}
	return resp, http.StatusAccepted, ""
}

func (s *Server) handleWorkerTailscaleUpdate(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if !validWorkerName(name) {
		http.Error(w, "invalid worker name", http.StatusBadRequest)
		return
	}
	resp, code, msg := s.requestWorkerTailscaleUpdate(name)
	if msg != "" {
		http.Error(w, msg, code)
		return
	}
	s.log.Info("tailscale update requested", "worker", name, "requested", resp.Requested, "by", principalFromContext(r.Context()).Name)
	s.writeJSON(w, code, resp)
}

// handleFleetTailscaleUpdate asks every worker Orchard knows, and the control plane, to update
// Tailscale. A control plane on the same Mac as a worker is that worker's update, asked once.
func (s *Server) handleFleetTailscaleUpdate(w http.ResponseWriter, r *http.Request) {
	workers, err := s.orchard.ListWorkers(r.Context())
	if err != nil {
		s.writeError(w, http.StatusBadGateway, err)
		return
	}
	resp := FleetTailscaleUpdateResponse{Workers: []TailscaleUpdateResponse{}}
	for _, wrk := range workers {
		if !validWorkerName(wrk.Name) {
			continue
		}
		one, _, msg := s.requestWorkerTailscaleUpdate(wrk.Name)
		if msg != "" {
			one = TailscaleUpdateResponse{Worker: wrk.Name, Note: "not asked: " + msg}
		}
		resp.Workers = append(resp.Workers, one)
	}
	if cp := s.controlPlaneTailscale(); cp != nil {
		switch {
		case cp.SameMachineAs != "":
			resp.ControlPlaneNote = "the control plane runs on " + cp.SameMachineAs + "'s Mac, whose update covers it"
		case cp.UpdateBlocked != "":
			resp.ControlPlaneNote = "not asked: " + cp.UpdateBlocked
		default:
			s.opts.TailscaleUpdate.Request()
			resp.ControlPlane = true
		}
	}
	s.log.Info("tailscale update requested for the whole fleet", "workers", len(resp.Workers), "by", principalFromContext(r.Context()).Name)
	s.writeJSON(w, http.StatusAccepted, resp)
}

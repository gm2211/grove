package server

import (
	"log/slog"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gm2211/grove/internal/broker"
	"github.com/gm2211/grove/internal/fleet"
)

// Updating grove on the fleet's Macs from the control plane, with no SSH.
//
// Every worker's credential broker already polls GET /broker/entries every 30 seconds with its
// own bound credential. On that poll it reports which grove it runs and how its self-update is
// doing (GroveReport, as request headers), and the answer tells it when an operator asked it to
// update (BrokerEntriesResponse.UpdateGrove). That is the whole channel: no new route for a
// broker credential (spec S5), and nothing the control plane says chooses what gets installed.
//
//	POST /workers/{name}/update   operator scope: ask that worker to update now
//	POST /fleet/update            operator scope: ask every worker and the control plane itself
//
// A request names no version and carries no code or URL. The worker does what its hourly
// self-update does (internal/cli/self_update.go): look up the latest release on GitHub, install it
// only if it is newer, matches the release's checksums.txt and its build provenance verifies
// (internal/provenance), and restart onto it once no job is using its broker. So the most a
// request can make a worker do is that, sooner: never a downgrade, never another build, and never
// while a job's credentials would be dropped. The worker's GET /fleet entry shows the result.
//
// The answer also says whether the machine's turn to update by itself has come (GroveRollout,
// internal/rollout). That can only hold an update back.

// Grove report headers, sent by a worker's broker on GET /broker/entries. They name versions,
// states and times, never a secret.
const (
	GroveVersionHeader       = "Grove-Version"
	GroveUpdateModeHeader    = "Grove-Update-Mode"
	GroveUpdateStateHeader   = "Grove-Update-State"
	GroveUpdateErrorHeader   = "Grove-Update-Error"
	GroveUpdateCheckedHeader = "Grove-Update-Checked"
	// GroveAccountHeader is the macOS account the worker runs as, so the panel can name whose
	// login keychain needs unlocking. An account name, never a secret.
	GroveAccountHeader = "Grove-Account"
	// GroveVMFirewallHeader carries a worker Mac's VM firewall state (fleet.VMFirewallLoaded or
	// fleet.VMFirewallMissing); a grove older than this header sends none.
	GroveVMFirewallHeader = "Grove-Vm-Firewall"
	// GroveKeychainHeader carries whether the worker user's login keychain is unlocked in the
	// worker daemon's session (fleet.KeychainUnlocked, KeychainLocked or KeychainUnlockFailed),
	// as the worker wrapper last saw it; a grove older than this header sends none.
	GroveKeychainHeader = "Grove-Keychain"
	// GroveRefusedHeader names the version the worker went back from, so a rollout of it stops
	// even when the control plane has restarted since.
	GroveRefusedHeader = "Grove-Refused"
	// GroveHostLoadHeader carries how loaded the worker's whole Mac is (fleet.HostLoad), so that grove
	// can hold back from an overloaded one; a grove older than this header sends none.
	GroveHostLoadHeader = "Grove-Host-Load"
	// GroveSitesHeader lists the sites beyond the base list that jobs reached through the worker's
	// broker (broker.Sites), comma-separated.
	GroveSitesHeader = "Grove-Other-Sites"
	// GroveVMDisksHeader carries how many GB of the worker Mac's disk each of its running VMs
	// holds ("name=gb,name=gb"), so the fleet reconciler can rebuild an idle one that grew past
	// its pool's limit (fleet.VMDisks). Names and numbers only.
	GroveVMDisksHeader = "Grove-Vm-Disks"
)

// maxVMDisks bounds the VMs one report names.
const maxVMDisks = 32

// FormatVMDisks writes sizes as the GroveVMDisksHeader value, by name, for a stable header.
func FormatVMDisks(sizes map[string]int) string {
	names := make([]string, 0, len(sizes))
	for n := range sizes {
		if validVMDiskName(n) && sizes[n] >= 0 {
			names = append(names, n)
		}
	}
	sort.Strings(names)
	if len(names) > maxVMDisks {
		names = names[:maxVMDisks]
	}
	parts := make([]string, len(names))
	for i, n := range names {
		parts[i] = n + "=" + strconv.Itoa(sizes[n])
	}
	return strings.Join(parts, ",")
}

// ParseVMDisks reads a GroveVMDisksHeader value strictly: a malformed pair is left out, never
// guessed at.
func ParseVMDisks(v string) map[string]int {
	out := map[string]int{}
	if v == "" {
		return nil
	}
	for _, pair := range strings.Split(v, ",") {
		if len(out) >= maxVMDisks {
			break
		}
		name, gb, ok := strings.Cut(pair, "=")
		n, err := strconv.Atoi(gb)
		if !ok || err != nil || n < 0 || n > 1_000_000 || !validVMDiskName(name) {
			continue
		}
		out[name] = n
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func validVMDiskName(n string) bool {
	if n == "" || len(n) > 63 {
		return false
	}
	for _, c := range n {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_' || c == '.') {
			return false
		}
	}
	return true
}

// Update modes: how a grove keeps itself current.
const (
	UpdateModeAuto     = "auto"       // installs new releases by itself, hourly, and on request
	UpdateModeManual   = "manual"     // update.auto: false; installs only on request
	UpdateModeHomebrew = "homebrew"   // Homebrew's binary: on request, the worker moves to its own copy
	UpdateModeReadOnly = "unwritable" // this user can't replace the binary
	UpdateModeDev      = "dev"        // a development build: never updated
)

// Update states.
const (
	UpdateStateIdle     = ""                 // nothing asked, nothing in flight
	UpdateStateWaiting  = "waiting-for-jobs" // asked; a job is using the broker, so not yet
	UpdateStateUpdating = "updating"         // downloading and verifying
	UpdateStateCurrent  = "up-to-date"       // the last look-up found nothing newer
	UpdateStateRestart  = "restarting"       // a newer grove is installed; restarting onto it
	UpdateStateFailed   = "failed"           // the last attempt failed (UpdateError says why)
)

// maxReportField bounds each report header: a version, a state or a one-line error.
const maxReportField = 300

// GroveReport is what a grove process says about itself: the worker's broker on each sync, and
// `grove serve` for the control plane.
type GroveReport struct {
	Version     string    `json:"version,omitempty"`
	UpdateMode  string    `json:"updateMode,omitempty"`
	UpdateState string    `json:"updateState,omitempty"`
	UpdateError string    `json:"updateError,omitempty"`
	CheckedAt   time.Time `json:"checkedAt,omitzero"`
	// Account is the account the reporting grove runs as (a worker's broker: the worker's account).
	Account string `json:"account,omitempty"`
	// VMFirewall is whether the reporting worker Mac's VM firewall is loaded ("loaded" or
	// "missing"; "" from a machine that is no worker Mac, or an older grove).
	VMFirewall string `json:"vmFirewall,omitempty"`
	// Keychain is whether the reporting worker Mac's login keychain is unlocked for its VMs
	// ("unlocked", "locked" or "unlock-failed"; "" when it doesn't say).
	Keychain string `json:"keychain,omitempty"`
	// HostLoad is how loaded the reporting worker's Mac is; nil when it doesn't say.
	HostLoad *fleet.HostLoad `json:"hostLoad,omitempty"`
	// Refused is the version this machine went back from because no job ran on it, until
	// it runs a newer one; else "".
	Refused string `json:"refused,omitempty"`
	// OtherSites are the sites beyond the base list that jobs reached from this worker since its
	// broker started. For an operator's eyes: a site's name can say what a job works on.
	OtherSites []string `json:"otherSites,omitempty"`
	// VMDisks is how many GB of this worker Mac's disk each running VM holds, by VM name.
	VMDisks map[string]int `json:"vmDisks,omitempty"`
}

// SetHeaders writes r into h as the report headers.
func (r GroveReport) SetHeaders(h http.Header) {
	set := func(k, v string) {
		if v = cleanReportField(v); v != "" {
			h.Set(k, v)
		}
	}
	set(GroveVersionHeader, r.Version)
	set(GroveUpdateModeHeader, r.UpdateMode)
	set(GroveUpdateStateHeader, r.UpdateState)
	set(GroveUpdateErrorHeader, r.UpdateError)
	set(GroveAccountHeader, r.Account)
	set(GroveVMFirewallHeader, r.VMFirewall)
	set(GroveKeychainHeader, r.Keychain)
	set(GroveRefusedHeader, r.Refused)
	if r.HostLoad != nil {
		set(GroveHostLoadHeader, r.HostLoad.String())
	}
	if len(r.OtherSites) > 0 {
		h.Set(GroveSitesHeader, strings.Join(r.OtherSites, ","))
	}
	if v := FormatVMDisks(r.VMDisks); v != "" {
		h.Set(GroveVMDisksHeader, v)
	}
	if !r.CheckedAt.IsZero() {
		h.Set(GroveUpdateCheckedHeader, r.CheckedAt.UTC().Format(time.RFC3339))
	}
}

// ParseGroveReport reads the report headers; ok is false when there is no version (an older
// grove, which sends none).
func ParseGroveReport(h http.Header) (GroveReport, bool) {
	r := GroveReport{
		Version:     cleanReportField(h.Get(GroveVersionHeader)),
		UpdateMode:  cleanReportField(h.Get(GroveUpdateModeHeader)),
		UpdateState: cleanReportField(h.Get(GroveUpdateStateHeader)),
		UpdateError: cleanReportField(h.Get(GroveUpdateErrorHeader)),
		Account:     cleanReportField(h.Get(GroveAccountHeader)),
		Refused:     cleanReportField(h.Get(GroveRefusedHeader)),
	}
	r.OtherSites = broker.ParseSites(h.Get(GroveSitesHeader))
<<<<<<< HEAD
	r.VMDisks = ParseVMDisks(h.Get(GroveVMDisksHeader))
=======
	if l, ok := fleet.ParseHostLoad(h.Get(GroveHostLoadHeader)); ok {
		r.HostLoad = &l
	}
>>>>>>> 60056451e3c80e41ec3cacb94b2000edb21fa327
	if v := h.Get(GroveVMFirewallHeader); v == fleet.VMFirewallLoaded || v == fleet.VMFirewallMissing {
		r.VMFirewall = v
	}
	switch v := h.Get(GroveKeychainHeader); v {
	case fleet.KeychainUnlocked, fleet.KeychainLocked, fleet.KeychainUnlockFailed:
		r.Keychain = v
	}
	if t, err := time.Parse(time.RFC3339, h.Get(GroveUpdateCheckedHeader)); err == nil {
		r.CheckedAt = t.UTC()
	}
	return r, r.Version != ""
}

// cleanReportField keeps one line of printable ASCII, capped: a header value, and later a line in
// the panel, that a worker controls.
func cleanReportField(v string) string {
	var b strings.Builder
	for _, c := range v {
		if b.Len() >= maxReportField {
			break
		}
		switch {
		case c == '\n' || c == '\r' || c == '\t':
			b.WriteByte(' ')
		case c >= 0x20 && c < 0x7f:
			b.WriteRune(c)
		}
	}
	return strings.TrimSpace(b.String())
}

// SelfUpdater is `grove serve`'s own self-update, for the control plane's line in GET /fleet and
// for POST /fleet/update.
type SelfUpdater interface {
	Report() GroveReport
	Request()
}

// updateRequestTTL is how long a request waits for its worker. A worker that stays busy (or
// offline) that long updates by itself on its hourly round anyway, if its update.auto allows.
const updateRequestTTL = 24 * time.Hour

// WorkerGrove is the grove line of a worker's GET /fleet entry.
type WorkerGrove struct {
	GroveReport
	// ReportedAt is when the worker's broker last reported; zero means never (an older grove,
	// or a broker credential issued before credentials were bound to their machine).
	ReportedAt      time.Time `json:"reportedAt,omitzero"`
	UpdateRequested bool      `json:"updateRequested,omitempty"`
	RequestedAt     time.Time `json:"requestedAt,omitzero"`
}

type workerGroveEntry struct {
	report      GroveReport
	reportedAt  time.Time
	requestedAt time.Time
	// versionAtRequest is the version the worker reported when the operator asked: a report of
	// any other version means it restarted onto the update.
	versionAtRequest string
}

// workerGroves holds each worker's last report and pending update request, in memory: after a
// control-plane restart the next poll (30 s) reports again, and a lost request is only an update
// that waits for the worker's hourly round.
type workerGroves struct {
	mu  sync.Mutex
	m   map[string]*workerGroveEntry
	now func() time.Time
}

func (g *workerGroves) clock() time.Time {
	if g.now != nil {
		return g.now()
	}
	return time.Now()
}

func (g *workerGroves) entry(worker string) *workerGroveEntry {
	if g.m == nil {
		g.m = map[string]*workerGroveEntry{}
	}
	e := g.m[worker]
	if e == nil {
		e = &workerGroveEntry{}
		g.m[worker] = e
	}
	return e
}

// settleLocked drops a request the worker has answered (it looked up releases after it was made,
// or runs another version than when it was made) or that expired.
func (g *workerGroves) settleLocked(e *workerGroveEntry, now time.Time) {
	if e.requestedAt.IsZero() {
		return
	}
	answered := e.report.CheckedAt.After(e.requestedAt) ||
		(e.versionAtRequest != "" && e.report.Version != "" && e.report.Version != e.versionAtRequest)
	if answered || now.Sub(e.requestedAt) > updateRequestTTL {
		e.requestedAt, e.versionAtRequest = time.Time{}, ""
	}
}

// observe records worker's report and says whether an update request is waiting for it.
func (g *workerGroves) observe(worker string, r GroveReport) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	now := g.clock()
	e := g.entry(worker)
	e.report, e.reportedAt = r, now
	g.settleLocked(e, now)
	return !e.requestedAt.IsZero()
}

// request asks worker to update on its next poll.
func (g *workerGroves) request(worker string) time.Time {
	g.mu.Lock()
	defer g.mu.Unlock()
	now := g.clock()
	e := g.entry(worker)
	e.requestedAt, e.versionAtRequest = now, e.report.Version
	return now
}

// status is worker's grove line for GET /fleet; nil when it never reported and nothing is asked.
func (g *workerGroves) status(worker string) *WorkerGrove {
	g.mu.Lock()
	defer g.mu.Unlock()
	e := g.m[worker]
	if e == nil {
		return nil
	}
	g.settleLocked(e, g.clock())
	return &WorkerGrove{
		GroveReport:     e.report,
		ReportedAt:      e.reportedAt,
		UpdateRequested: !e.requestedAt.IsZero(),
		RequestedAt:     e.requestedAt,
	}
}

// WorkerGroveVersion is the grove version worker's broker last reported, or "".
func (s *Server) WorkerGroveVersion(worker string) string {
	if g := s.workerGroves.status(worker); g != nil {
		return g.Version
	}
	return ""
}

// GroveHold is BrokerEntriesResponse.GroveRollout for a machine whose turn has not come.
const GroveHold = "hold"

// GroveRollout orders the fleet's updates (internal/rollout.Rollout).
type GroveRollout interface {
	// Allowed is the version machine may update to by itself now, or "" while it must wait.
	Allowed(machine string) string
	// Refresh looks for a new release soon.
	Refresh()
}

func (s *Server) groveRollout(machine string) string {
	if _, ok := s.ownerOrders.get(machine, time.Now()); ok {
		return GroveHold // the owner sent it to an older release: don't bring it forward meanwhile
	}
	if s.opts.Rollout == nil {
		return ""
	}
	if v := s.opts.Rollout.Allowed(machine); v != "" {
		return v
	}
	return GroveHold
}

// WorkerGroveReport is what worker's broker last reported, and when; zero when it never did.
func (s *Server) WorkerGroveReport(worker string) (GroveReport, time.Time) {
	if g := s.workerGroves.status(worker); g != nil {
		return g.GroveReport, g.ReportedAt
	}
	return GroveReport{}, time.Time{}
}

// observeGroveReport records the report a bound broker credential's sync carries and says
// whether its worker should update now.
func (s *Server) observeGroveReport(r *http.Request, worker string) bool {
	rep, ok := ParseGroveReport(r.Header)
	if !ok {
		return false
	}
	return s.workerGroves.observe(worker, rep)
}

// observeVMFirewall records what a worker's bound broker credential says about its Mac's VM
// firewall, for the fleet reconciler (fleet.VMFirewalls). A GPU node's poll is never passed here.
func (s *Server) observeVMFirewall(r *http.Request, worker string) {
	rep, ok := ParseGroveReport(r.Header)
	if !ok || s.opts.VMFirewalls == nil {
		return
	}
	if s.opts.VMFirewalls.Observe(worker, rep.VMFirewall) {
		slog.Info("server: worker reported its VM firewall", "worker", worker, "state", rep.VMFirewall)
	}
}

// observeHostLoad records how loaded a worker says its Mac is, for the fleet reconciler
// (fleet.HostLoads). Like observeVMFirewall, only for a bound worker credential.
func (s *Server) observeHostLoad(r *http.Request, worker string) {
	rep, ok := ParseGroveReport(r.Header)
	if !ok || rep.HostLoad == nil || s.opts.HostLoads == nil {
		return
	}
	if s.opts.HostLoads.Observe(worker, *rep.HostLoad) {
		_, over := s.opts.HostLoads.Overloaded(worker)
		s.log.Warn("server: whether grove holds back from an overloaded worker changed", "worker", worker, "overloaded", over, "load", rep.HostLoad.String())
	}
}

// WorkerUpdateResponse is what POST /workers/{name}/update answers.
type WorkerUpdateResponse struct {
	Worker      string    `json:"worker"`
	Requested   bool      `json:"requested"`
	RequestedAt time.Time `json:"requestedAt,omitzero"`
	// Note says what will happen, or why nothing will (a Homebrew install, an old grove).
	Note string `json:"note,omitempty"`
}

// FleetUpdateResponse is what POST /fleet/update answers.
type FleetUpdateResponse struct {
	Workers      []WorkerUpdateResponse `json:"workers"`
	ControlPlane bool                   `json:"controlPlane"`
}

func (s *Server) requestWorkerUpdate(name string) (WorkerUpdateResponse, int, string) {
	if s.workerBrokerUnbound(name) {
		return WorkerUpdateResponse{}, http.StatusConflict, "this worker's broker credential was issued before credentials were bound to their machine, so it is not told to update; run `grove setup` on that Mac once"
	}
	at := s.workerGroves.request(name)
	resp := WorkerUpdateResponse{Worker: name, Requested: true, RequestedAt: at}
	st := s.workerGroves.status(name)
	switch {
	case st == nil || st.ReportedAt.IsZero():
		resp.Note = "this worker has not reported its grove version yet (it runs a grove older than 0.1.76, or its broker is not running); it updates on its next poll if it can"
	case st.UpdateMode == UpdateModeHomebrew:
		resp.Note = "this worker's grove is Homebrew's, which its user can't upgrade: it installs its own verified copy in ~/.local/bin and switches its worker to it, once no job is running there"
	case st.UpdateMode == UpdateModeReadOnly:
		resp.Note = "this worker's user can't replace its grove binary; it will report why"
	case st.UpdateMode == UpdateModeDev:
		resp.Note = "this worker runs a development build, which never updates"
	default:
		resp.Note = "the worker updates on its next poll (within a minute) once no job is running on it, then restarts"
	}
	return resp, http.StatusAccepted, ""
}

func (s *Server) handleWorkerUpdate(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if !validWorkerName(name) {
		http.Error(w, "invalid worker name", http.StatusBadRequest)
		return
	}
	resp, code, msg := s.requestWorkerUpdate(name)
	if msg != "" {
		http.Error(w, msg, code)
		return
	}
	s.log.Info("grove update requested", "worker", name, "by", principalFromContext(r.Context()).Name)
	s.writeJSON(w, code, resp)
}

// handleFleetUpdate asks every worker Orchard knows, and this control plane, to update.
func (s *Server) handleFleetUpdate(w http.ResponseWriter, r *http.Request) {
	workers, err := s.orchard.ListWorkers(r.Context())
	if err != nil {
		s.writeError(w, http.StatusBadGateway, err)
		return
	}
	resp := FleetUpdateResponse{Workers: []WorkerUpdateResponse{}}
	for _, wrk := range workers {
		if !validWorkerName(wrk.Name) {
			continue
		}
		if st := s.workerGroves.status(wrk.Name); s.opts.Rollout != nil && st != nil && st.UpdateMode == UpdateModeAuto {
			resp.Workers = append(resp.Workers, WorkerUpdateResponse{Worker: wrk.Name,
				Note: "updates in its turn: one worker first, then the others one at a time, the control plane last"})
			continue
		}
		one, _, msg := s.requestWorkerUpdate(wrk.Name)
		if msg != "" {
			one = WorkerUpdateResponse{Worker: wrk.Name, Note: msg}
		}
		resp.Workers = append(resp.Workers, one)
	}
	if s.opts.Rollout != nil {
		s.opts.Rollout.Refresh()
	}
	if s.opts.SelfUpdate != nil {
		s.opts.SelfUpdate.Request()
		resp.ControlPlane = true
	}
	s.log.Info("grove update requested for the whole fleet", "workers", len(resp.Workers), "by", principalFromContext(r.Context()).Name)
	s.writeJSON(w, http.StatusAccepted, resp)
}

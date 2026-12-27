package server

import (
	"context"
	"net/http"
	"time"

	"github.com/gm2211/grove/internal/broker"
	"github.com/gm2211/grove/internal/fleet"
	"github.com/gm2211/grove/internal/nomadprobe"
	"github.com/gm2211/grove/internal/ownerkey"
	"github.com/gm2211/grove/internal/sshprobe"
)

// BrokerEntriesResponse is GET /broker/entries: every live entry for the calling worker's broker.
type BrokerEntriesResponse struct {
	Entries []broker.Entry `json:"entries"`
	// KeychainUnlock is the worker user's login password, when an operator typed it into the
	// panel for this worker (POST /workers/{name}/unlock-keychain) and no earlier poll took it. It
	// is handed over once and then forgotten (handlers_keychain.go).
	KeychainUnlock string `json:"keychainUnlock,omitempty"`
	// VMImagePull is the registry login for the VM images of the pools that select this worker,
	// present only when the worker asked for it (?vmImagePull=1, once, from its Orchard wrapper
	// at start) and an armed credential covers one of those images. Never in the broker's own
	// polls, never for a job or VM identity (only this route's broker-scoped credential gets here).
	VMImagePull *VMImagePullLogin `json:"vmImagePull,omitempty"`
	// UpdateGrove asks the worker to update grove now: an operator asked for it
	// (POST /workers/{name}/update or /fleet/update) and the worker has not answered yet. It names
	// no version; the worker installs only the latest verified release (handlers_update.go).
	UpdateGrove bool `json:"updateGrove,omitempty"`
	// GroveRollout is the one version the worker may update to by itself now, GroveHold when it
	// must wait its turn, or "" from a control plane that orders no updates. It can only hold an
	// update back: the worker still installs nothing but the latest verified release.
	GroveRollout string `json:"groveRollout,omitempty"`
	// JobCheck is what the control plane's test jobs say about the grove version this worker just
	// reported: "passed", "failing" or "" (nomadprobe.Watch.Verdict). On "passed" the worker keeps a
	// copy of that version; on "failing" it goes back to the copy it kept before, if any
	// (install.GoBack). It names no version: which one that is, only the worker knows.
	JobCheck string `json:"jobCheck,omitempty"`
	// OwnerOrder is an order signed with the fleet owner's own key that names this worker. The
	// worker checks the signature against the keys it trusts (internal/ownerkey).
	OwnerOrder *ownerkey.Signed `json:"ownerOrder,omitempty"`
	// UpdateTailscale asks the worker to update its Mac's Tailscale now: an operator asked for it
	// (POST /workers/{name}/tailscale/update or /fleet/tailscale/update) and the worker has not
	// answered yet. It names no version; the worker's root helper picks the latest itself
	// (handlers_tailscale.go).
	UpdateTailscale bool `json:"updateTailscale,omitempty"`
	// JobsRunning is whether a job is running or being set up on this worker's Mac; absent when
	// the control plane can't tell (and from an older one). The broker waits for false before it
	// updates grove or Tailscale on its own (handlers_jobsrunning.go).
	JobsRunning *bool `json:"jobsRunning,omitempty"`
	// GPUNode is where an approved GPU node stands (only for a credential of RoleGPUNode), and
	// NomadNode its Nomad identity when it asked for one with ?nomadNode=1 (handlers_gpunode.go).
	// Never for a worker, job, VM, device or operator identity.
	GPUNode   *GPUNodeStatus      `json:"gpuNode,omitempty"`
	NomadNode *fleet.NodeIdentity `json:"nomadNode,omitempty"`
	// NotJoined is this worker's own VMs that have run for fleet.NotJoinedAfter with no ready
	// Nomad node: names, times and the last Nomad error, never a credential. Only a bound worker
	// credential gets it, and only its own worker's (spec S5: no new route); `grove doctor` on the
	// worker reads it from not-joined.json.
	NotJoined []fleet.Problem `json:"notJoined,omitempty"`
	// VMs is every VM this worker has, with whether each is a ready Nomad node (same audience as
	// NotJoined). Rejoin answers the worker's request (WorkerRequestHeader) to rebuild its
	// not-joined VMs. Neither carries a credential.
	VMs    []fleet.WorkerVM    `json:"vms,omitempty"`
	Rejoin *fleet.RejoinAnswer `json:"rejoin,omitempty"`
	// Probe answers the worker's request (WorkerRequestHeader `probe=`) for a test job on each of
	// its VMs: not done while it runs, then the result per VM. Only a bound worker credential
	// gets it, only about its own worker's VMs.
	Probe *nomadprobe.Result `json:"probe,omitempty"`
	// SSH answers the worker's request (WorkerRequestHeader `ssh=`) to prove that the control
	// plane can `tailscale ssh` to it: not done while it runs, then the verdict. Same audience as
	// Probe; it never carries a link.
	SSH *sshprobe.Result `json:"ssh,omitempty"`
}

// VMImagePullLogin is the registry login a worker's Orchard worker hands Tart to pull its pools' VM
// images on the host. Its String and GoString never print the token.
type VMImagePullLogin struct {
	Registry string `json:"registry"`
	User     string `json:"user"`
	Token    string `json:"token"`
}

func (l VMImagePullLogin) String() string {
	return "server.VMImagePullLogin{" + l.Registry + ", " + l.User + ", token elided}"
}
func (l VMImagePullLogin) GoString() string { return l.String() }

// vmImagePullFor is the login for worker's pools' VM images, or nil: nothing armed, no fleet to
// say which pools select the worker, or none of their images inside the armed scope.
func (s *Server) vmImagePullFor(ctx context.Context, worker string) *VMImagePullLogin {
	if s.opts.RegistryAuth == nil || s.opts.WorkerVMImages == nil {
		return nil
	}
	images, err := s.opts.WorkerVMImages(ctx, worker)
	if err != nil {
		s.log.Warn("broker: cannot tell which VM images this worker pulls; handing it no registry login", "worker", worker, "err", err)
		return nil
	}
	cred, ok := s.opts.RegistryAuth.LoginForVMImages(images)
	if !ok {
		return nil
	}
	return &VMImagePullLogin{Registry: cred.Registry, User: cred.User, Token: cred.Token}
}

// handleBrokerEntries serves a worker's broker its entries, real tokens included. It is the only
// route that returns a credential, so it takes a credential whose only scope is ScopeBroker, never
// the operator's: an operator token that leaks must not also leak every running job's tokens.
// That holds only because the operator token can't mint such a credential either: join approval
// alone issues one (AccessStore.IssueJoinedBound; POST /access/devices refuses the scope), named
// after the worker it serves, so one worker's broker can't read another's entries, and bound to
// the machine that joined, so the token is no use from anywhere else (brokerPeerAllowed).
func (s *Server) handleBrokerEntries(w http.ResponseWriter, r *http.Request) {
	p := principalFromContext(r.Context())
	if len(p.Scopes) != 1 || p.Scopes[0] != ScopeBroker || len(p.Tags) > 0 {
		http.Error(w, "forbidden: needs a device credential with the broker scope", http.StatusForbidden)
		return
	}
	if !s.brokerPeerAllowed(r, p) {
		http.Error(w, "forbidden: this broker credential is bound to the machine that joined with it; run `grove setup` on this Mac for its own", http.StatusForbidden)
		return
	}
	if s.opts.AccessStore != nil && s.opts.AccessStore.Role(p.ID) == RoleGPUNode {
		// A GPU node runs no broker: it gets no job's entries, no keychain password and no
		// registry login, only where it stands, its Nomad identity and grove's update request.
		if !s.brokerBound(p) {
			http.Error(w, "forbidden: a GPU node credential must be bound to its machine", http.StatusForbidden)
			return
		}
		s.brokerPolls.record(p.Name, time.Now())
		resp := BrokerEntriesResponse{Entries: []broker.Entry{}}
		resp.UpdateGrove = s.observeGroveReport(r, p.Name)
		resp.GroveRollout = s.groveRollout(p.Name)
		s.gpuNodePoll(r, p.Name, &resp)
		w.Header().Set("Cache-Control", "no-store")
		s.writeJSON(w, http.StatusOK, resp)
		return
	}
	entries, err := s.dispatch.BrokerEntries(r.Context(), p.Name)
	if err != nil {
		s.writeError(w, http.StatusBadGateway, err)
		return
	}
	if entries == nil {
		entries = []broker.Entry{}
	}
	resp := BrokerEntriesResponse{Entries: entries}
	if !s.brokerBound(p) {
		// A credential from before bindings existed works from any tailnet address, so it gets its
		// jobs' entries (the worker keeps running) and nothing more: never the worker user's
		// keychain password, never the registry login. `grove setup` on the Mac replaces it.
		w.Header().Set("Cache-Control", "no-store")
		s.writeJSON(w, http.StatusOK, resp)
		return
	}
	s.brokerPolls.record(p.Name, time.Now())
	s.observeBrokerCA(r, p.Name)
	resp.JobsRunning = s.jobsRunningOn(r.Context(), p.Name)
	s.observeVMFirewall(r, p.Name)
	s.observeHostLoad(r, p.Name)
	resp.UpdateGrove = s.observeGroveReport(r, p.Name)
	resp.GroveRollout = s.groveRollout(p.Name)
	if rep, ok := ParseGroveReport(r.Header); ok && s.opts.JobCheck != nil {
		resp.JobCheck = s.opts.JobCheck(p.Name, rep.Version)
	}
	if order, ok := s.ownerOrders.get(p.Name, time.Now()); ok {
		resp.OwnerOrder = &order.signed
	}
	resp.UpdateTailscale = s.observeTailscaleReport(r, p.Name)
	resp.NotJoined = s.notJoinedFor(p.Name)
	resp.VMs = s.fleetReconcile.WorkerVMsFor(p.Name)
	req := parseWorkerRequest(r.Header.Get(WorkerRequestHeader))
	resp.Rejoin = s.observeRejoinRequest(req.rejoin, p.Name)
	resp.Probe = s.observeProbeRequest(req.probe, p.Name)
	resp.SSH = s.observeSSHRequest(req.ssh, p)
	if pw, ok := s.keychainUnlocks.take(p.Name); ok {
		resp.KeychainUnlock = pw
		s.log.Info("keychain unlock collected by the worker's broker", "worker", p.Name)
		go s.rebuildLockedVMs(p.Name)
	}
	if r.URL.Query().Get("vmImagePull") == "1" {
		if login := s.vmImagePullFor(r.Context(), p.Name); login != nil {
			resp.VMImagePull = login
			s.log.Info("registry login for VM images collected by the worker", "worker", p.Name, "registry", login.Registry, "user", login.User)
		}
	}
	w.Header().Set("Cache-Control", "no-store")
	s.writeJSON(w, http.StatusOK, resp)
}

// BrokerCAMadeHeader is the header a worker's broker sends on GET /broker/entries: when it made
// the CA it serves (RFC 3339). A shared VM that booted before then trusts an older CA, and the
// fleet reconciler rebuilds it once idle (fleet.BrokerCAs). It names a time, never a key.
const BrokerCAMadeHeader = "Grove-Broker-Ca-Made"

// observeBrokerCA records BrokerCAMadeHeader for worker. Only a bound broker credential's sync
// gets here: anything else that claimed a new CA could make the reconciler rebuild idle VMs.
func (s *Server) observeBrokerCA(r *http.Request, worker string) {
	v := r.Header.Get(BrokerCAMadeHeader)
	if v == "" || s.opts.BrokerCAs == nil {
		return
	}
	made, err := time.Parse(time.RFC3339, v)
	if err != nil {
		return
	}
	if s.opts.BrokerCAs.Observe(worker, made, time.Now()) {
		s.log.Info("worker's credential broker reports its CA; VMs that booted before it are rebuilt once idle", "worker", worker, "caMade", made.UTC().Format(time.RFC3339))
	}
}

// brokerBound reports whether p's broker credential is bound to a machine (see Binding). Only a
// bound one is handed the keychain unlock or the VM image login.
func (s *Server) brokerBound(p Principal) bool {
	if s.opts.AccessStore == nil {
		return false
	}
	bind, ok := s.opts.AccessStore.Binding(p.ID)
	return ok && bind.Bound()
}

// workerBrokerUnbound reports whether worker has broker credentials and none of them is bound, so
// nothing could safely collect a secret queued for it.
func (s *Server) workerBrokerUnbound(worker string) bool {
	if s.opts.AccessStore == nil {
		return false
	}
	binds := s.opts.AccessStore.BrokerBindings(worker)
	for _, b := range binds {
		if b.Bound() {
			return false
		}
	}
	return len(binds) > 0
}

// brokerPeerAllowed reports whether r comes from the machine p's broker credential is bound to:
// the Tailscale node that joined when Tailscale can name both, otherwise the address the join
// request came from. That covers a worker on the control plane's own Mac, whose broker reaches
// `grove serve` from this machine's own tailnet address or from loopback, the same address its
// join came from. The local socket has no peer address and so never matches a binding.
//
// A credential from before bindings existed has none and keeps working from anywhere for its
// jobs' entries only (handleBrokerEntries withholds the keychain unlock and the VM image login),
// with one warning per credential: the worker gets a bound one the next time `grove setup` runs.
func (s *Server) brokerPeerAllowed(r *http.Request, p Principal) bool {
	if s.opts.AccessStore == nil {
		// A broker-only principal always comes from the store; without one there is nothing to
		// check it against.
		return false
	}
	bind, ok := s.opts.AccessStore.Binding(p.ID)
	if !ok {
		return false
	}
	if !bind.Bound() {
		if _, warned := s.unboundBrokerWarned.LoadOrStore(p.ID, true); !warned {
			s.log.Warn("broker: this worker's broker credential is not bound to its machine (it was issued before credentials were bound), so it works from any tailnet address and is handed no keychain unlock or registry login; run `grove setup` on that Mac again to replace it",
				"worker", p.Name, "device", p.ID)
		}
		return true
	}
	ip := peerIP(r)
	if ip == "" {
		s.log.Warn("broker: refusing a bound broker credential presented with no peer address (local socket)", "worker", p.Name, "device", p.ID)
		return false
	}
	node := ""
	if bind.Node != "" {
		// A lookup that fails leaves the address to decide: the caller can't make tailscaled
		// fail, and the address is the one the join was verified against.
		if id, ok := s.identifyPeer(r.Context(), ip); ok {
			node = id.StableID
		}
	}
	if !bind.Matches(ip, node) {
		s.log.Warn("broker: refusing a broker credential presented from a machine it is not bound to",
			"worker", p.Name, "device", p.ID, "from", ip, "fromNode", node, "boundIP", bind.IP, "boundNode", bind.Node)
		return false
	}
	return true
}

// notJoinedFor is worker's not-joined VMs with the grove version it reports and the fix, as
// /fleet words them.
func (s *Server) notJoinedFor(worker string) []fleet.Problem {
	problems := s.fleetReconcile.NotJoinedFor(worker)
	ver := ""
	if g := s.workerGroves.status(worker); g != nil {
		ver = g.Version
	}
	for i := range problems {
		problems[i].Grove, problems[i].Fix = ver, fleet.NotJoinedFix(ver)
	}
	return problems
}

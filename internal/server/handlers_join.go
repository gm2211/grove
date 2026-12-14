package server

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/netip"
	"sort"
	"strings"
	"sync"
	"time"
)

const joinTTL = 10 * time.Minute
const maxPendingJoins = 256

// maxPendingJoinsPerSource caps the requests one address may have waiting for approval, so one
// tailnet peer can't fill the global table (or an operator's approval list) by itself.
const maxPendingJoinsPerSource = 5

// joinDeniedKeep is how long a denied request stays, so the joiner's next poll learns it was
// denied instead of seeing it vanish.
const joinDeniedKeep = 2 * time.Minute

// maxJoinRequestBody bounds POST /join/requests, the one route that reads a body from a caller
// with no credential: a name and an address.
const maxJoinRequestBody = 4 << 10

type joinRequest struct {
	ID, Secret, Code, Name, TailnetIP string
	ExpiresAt                         time.Time
	ApprovedAt                        time.Time
	Approved                          bool
	Approving                         bool
	// Denied: the operator refused this request. It is kept for joinDeniedKeep so the asker's
	// next poll says why it stopped, and never holds a credential.
	Denied                bool
	BootstrapToken        string
	ClientToken, DeviceID string
	// BrokerToken is the worker's credential-broker credential: only ScopeBroker, named after
	// the worker, so its `grove broker` can pull the entries of jobs placed on it. It is bound to
	// TailnetIP, the address this request came from, and to that address's Tailscale node.
	BrokerToken, BrokerDeviceID string
	// BrokerOnly asks for the broker credential alone: no Orchard bootstrap token, no dispatch
	// credential. The control plane's own worker joins this way (`grove install --role worker`
	// there), since it registers with Orchard without a join.
	BrokerOnly bool
	// GPUNode asks to join as a GPU node (a Windows/WSL2 or Linux machine with an NVIDIA card that
	// runs its own Nomad client): a broker credential alone, like BrokerOnly, marked RoleGPUNode,
	// which is what lets it fetch a Nomad identity for the fleet's GPU node pool.
	GPUNode bool
}

type joinStore struct {
	mu   sync.Mutex
	byID map[string]*joinRequest
}

func newJoinStore() *joinStore { return &joinStore{byID: map[string]*joinRequest{}} }

// ActiveJoins counts the join requests a restart would lose: waiting for approval, or approved
// and not yet collected. They live only in memory (they hold fresh credentials), so `grove serve`
// doesn't restart itself for an update while there are any: a Mac told it has ten minutes to be
// approved must get them.
func (s *Server) ActiveJoins() int {
	now := time.Now()
	s.joins.mu.Lock()
	defer s.joins.mu.Unlock()
	n := 0
	for _, jr := range s.joins.byID {
		if now.Before(jr.ExpiresAt) && !jr.Denied {
			n++
		}
	}
	return n
}

func randomJoinString(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

func (s *Server) handleCreateJoinRequest(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Name       string `json:"name"`
		TailnetIP  string `json:"tailnetIp"`
		BrokerOnly bool   `json:"brokerOnly"`
		GPUNode    bool   `json:"gpuNode"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxJoinRequestBody)).Decode(&in); err != nil || strings.TrimSpace(in.Name) == "" {
		http.Error(w, "worker name is required", http.StatusBadRequest)
		return
	}
	// The name becomes the name of a broker credential and of a worker:snooze:<name> scope.
	if !validWorkerName(strings.TrimSpace(in.Name)) {
		http.Error(w, "worker name may hold only letters, digits, '-', '.' and '_' (128 at most)", http.StatusBadRequest)
		return
	}
	claimed, err := netip.ParseAddr(in.TailnetIP)
	if err != nil {
		http.Error(w, "valid tailnet IP is required", http.StatusBadRequest)
		return
	}
	// The verified source is what the broker credential gets bound to, so it is kept in the one
	// canonical form peerIP gives every later request.
	source := peerIP(r)
	if source == "" || source != claimed.Unmap().String() {
		http.Error(w, "submitted tailnet IP does not match connection source", http.StatusForbidden)
		return
	}
	id, err := randomJoinString(24)
	if err != nil {
		s.writeError(w, 500, err)
		return
	}
	secret, err := randomJoinString(32)
	if err != nil {
		s.writeError(w, 500, err)
		return
	}
	codeRaw, err := randomJoinString(6)
	if err != nil {
		s.writeError(w, 500, err)
		return
	}
	code := strings.ToUpper(codeRaw[:8])
	jr := &joinRequest{ID: id, Secret: secret, Code: code, Name: strings.TrimSpace(in.Name), TailnetIP: source, BrokerOnly: in.BrokerOnly || in.GPUNode, GPUNode: in.GPUNode, ExpiresAt: time.Now().Add(joinTTL)}
	s.joins.mu.Lock()
	fromSource := 0
	for existingID, existing := range s.joins.byID {
		if time.Now().After(existing.ExpiresAt) {
			delete(s.joins.byID, existingID)
			continue
		}
		if existing.TailnetIP == source && !existing.Approved && !existing.Denied {
			fromSource++
		}
	}
	if len(s.joins.byID) >= maxPendingJoins {
		s.joins.mu.Unlock()
		http.Error(w, "too many pending join requests", http.StatusTooManyRequests)
		return
	}
	if fromSource >= maxPendingJoinsPerSource {
		s.joins.mu.Unlock()
		http.Error(w, "too many pending join requests from this address; approve one or wait for them to expire", http.StatusTooManyRequests)
		return
	}
	s.joins.byID[id] = jr
	s.joins.mu.Unlock()
	// expiresIn is the wait in seconds, so the asker can time it on its own clock: expiresAt is
	// this machine's clock, and a joining Mac whose clock runs ahead would give up early.
	out := map[string]any{"id": id, "secret": secret, "code": code, "expiresAt": jr.ExpiresAt.UTC(), "expiresIn": int(joinTTL / time.Second)}
	if jr.BrokerOnly {
		// Echoed so the asker can tell a control plane that understood it from an older one that
		// would run a full join.
		out["brokerOnly"] = true
	}
	if jr.GPUNode {
		out["gpuNode"] = true
	}
	s.writeJSON(w, http.StatusCreated, out)
}

// Why approving a join needs `grove join approve CODE --replace`.
const (
	// joinReplaceOtherMachine: a worker by this name exists and its broker credential is not
	// bound to the machine asking.
	joinReplaceOtherMachine = "other-machine"
	// joinReplaceLiveWorker: the request comes from the worker's own address while that worker's
	// broker is running there. The address says which machine asks, not who on it: the worker's
	// user running `grove setup` again, a process of another user on that Mac, or a VM behind its
	// NAT on a host with no firewall.
	joinReplaceLiveWorker = "live-worker"
)

// brokerLiveWindow is how recently a worker's bound broker credential must have polled for the
// worker to count as running. A broker polls every 30 s.
const brokerLiveWindow = 5 * time.Minute

// brokerPolls remembers when each worker's bound broker credential last read its entries, in
// memory: after a control-plane restart the next poll (30 s) fills it again.
type brokerPolls struct {
	mu sync.Mutex
	m  map[string]time.Time
}

func (b *brokerPolls) record(worker string, at time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.m == nil {
		b.m = map[string]time.Time{}
	}
	b.m[worker] = at
}

func (b *brokerPolls) last(worker string) time.Time {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.m[worker]
}

// joinReplaces reports why approving a join named name from the machine at ip (Tailscale node id
// node, "" when unknown) would hand the asker the place of a worker that already exists, or "".
//
// From another machine (joinReplaceOtherMachine): Orchard lists a worker by that name, or a live
// broker credential carries it, and none of those credentials is bound to this machine. A worker
// that enrolled before credentials were bound has nothing to compare with, so it counts until it
// has joined once more. When Orchard can't be listed the answer is this too: an approval must not
// go ahead on the guess that the name is free.
//
// From the worker's own address (joinReplaceLiveWorker): a credential is bound to this machine
// and polled within brokerLiveWindow. The address alone doesn't say the worker's own user is
// asking, and whoever is approved is handed that worker's broker credential. With no recent poll
// (a Mac being set up again after its worker stopped) the same machine re-joins with one click;
// `grove setup` run again on a working Mac needs --replace.
func (s *Server) joinReplaces(ctx context.Context, name, ip, node string) (string, error) {
	// A worker an emergency cutoff severed has no live broker credential left; the machines its
	// revoked ones were bound to stand in for them, so the same Mac re-enrols without --replace
	// and any other machine still needs it.
	if bindings := s.opts.Cutoff.Bindings(name); len(bindings) > 0 {
		for _, b := range bindings {
			if b.Matches(ip, node) {
				return "", nil
			}
		}
		return joinReplaceOtherMachine, nil
	}
	var bindings []Binding
	if s.opts.AccessStore != nil {
		bindings = s.opts.AccessStore.BrokerBindings(name)
	}
	for _, b := range bindings {
		if b.Matches(ip, node) {
			if last := s.brokerPolls.last(name); !last.IsZero() && time.Since(last) < brokerLiveWindow {
				return joinReplaceLiveWorker, nil
			}
			return "", nil
		}
	}
	if len(bindings) > 0 {
		return joinReplaceOtherMachine, nil
	}
	if s.orchard == nil {
		return "", nil
	}
	workers, err := s.orchard.ListWorkers(ctx)
	if err != nil {
		return joinReplaceOtherMachine, err
	}
	for _, worker := range workers {
		if worker.Name == name {
			return joinReplaceOtherMachine, nil
		}
	}
	return "", nil
}

func (s *Server) handlePollJoinRequest(w http.ResponseWriter, r *http.Request) {
	id, secret := r.PathValue("id"), r.Header.Get("X-Grove-Join-Secret")
	s.joins.mu.Lock()
	defer s.joins.mu.Unlock()
	jr := s.joins.byID[id]
	if jr == nil || subtleEqual(jr.Secret, secret) == false {
		http.Error(w, "join request not found", http.StatusNotFound)
		return
	}
	if time.Now().After(jr.ExpiresAt) {
		delete(s.joins.byID, id)
		http.Error(w, "join request expired", http.StatusGone)
		return
	}
	if jr.Denied {
		s.writeJSON(w, http.StatusForbidden, map[string]string{"status": "denied"})
		return
	}
	if !jr.Approved {
		s.writeJSON(w, http.StatusAccepted, map[string]string{"status": "pending"})
		return
	}
	if jr.BrokerOnly {
		if r.Header.Get("X-Grove-Join-Phase") == "verify" {
			// The asker has the credential: forget the request, and retire the broker credentials
			// this one replaces (it asked because it holds none of them).
			delete(s.joins.byID, id)
			if revoked, err := s.opts.AccessStore.RevokeSupersededBroker(jr.Name, jr.BrokerDeviceID); err != nil {
				slog.Warn("join: could not revoke superseded broker credentials", "name", jr.Name, "err", err)
			} else if len(revoked) > 0 {
				slog.Info("join: revoked superseded broker credentials", "name", jr.Name, "count", len(revoked))
			}
			s.writeJSON(w, http.StatusOK, map[string]any{"status": "done"})
			return
		}
		s.writeJSON(w, http.StatusOK, map[string]any{
			"status": "approved", "brokerOnly": true, "serverUrl": s.opts.ServerURL,
			"brokerToken": jr.BrokerToken, "brokerDeviceId": jr.BrokerDeviceID,
		})
		return
	}
	if jr.BootstrapToken != "" && r.Header.Get("X-Grove-Join-Phase") == "verify" {
		name := jr.Name
		s.joins.mu.Unlock()
		workers, err := s.orchard.ListWorkers(r.Context())
		s.joins.mu.Lock()
		if err != nil {
			s.writeError(w, http.StatusBadGateway, errors.New("check worker registration"))
			return
		}
		online := false
		for _, worker := range workers {
			if worker.Name == name && !worker.Offline && worker.LastSeen.After(jr.ApprovedAt) {
				online = true
				break
			}
		}
		if online {
			delete(s.joins.byID, id)
			// Enrollment finished with the new credential, so this Mac's earlier ones (from
			// previous `grove setup` runs) are dead weight that still authenticates.
			if revoked, err := s.opts.AccessStore.RevokeSuperseded(jr.Name, jr.DeviceID, jr.BrokerDeviceID); err != nil {
				slog.Warn("join: could not revoke superseded device credentials", "name", jr.Name, "err", err)
			} else if len(revoked) > 0 {
				slog.Info("join: revoked superseded device credentials", "name", jr.Name, "count", len(revoked))
			}
			s.writeJSON(w, http.StatusOK, map[string]any{"status": "online", "workerOnline": true})
			return
		}
		// Delivery is idempotent until Orchard reports this worker online. A dropped HTTP
		// response therefore cannot strand setup with an unrecoverable credential.
		s.writeJSON(w, http.StatusOK, map[string]any{
			"status": "approved", "controllerUrl": s.opts.ControllerURL, "bootstrapToken": jr.BootstrapToken, "serverUrl": s.opts.ServerURL,
			"clientToken": jr.ClientToken, "deviceId": jr.DeviceID,
			"brokerToken": jr.BrokerToken, "brokerDeviceId": jr.BrokerDeviceID,
		})
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]any{
		"status": "approved", "controllerUrl": s.opts.ControllerURL, "bootstrapToken": jr.BootstrapToken, "serverUrl": s.opts.ServerURL,
		"clientToken": jr.ClientToken, "deviceId": jr.DeviceID,
		"brokerToken": jr.BrokerToken, "brokerDeviceId": jr.BrokerDeviceID,
	})
}

func subtleEqual(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	var diff byte
	for i := range a {
		diff |= a[i] ^ b[i]
	}
	return diff == 0
}

func (s *Server) handleApproveJoinRequest(w http.ResponseWriter, r *http.Request) {
	code := strings.ToUpper(r.PathValue("code"))
	s.joins.mu.Lock()
	var jr *joinRequest
	for _, candidate := range s.joins.byID {
		if candidate.Code == code && !candidate.Denied && time.Now().Before(candidate.ExpiresAt) {
			jr = candidate
			break
		}
	}
	s.joins.mu.Unlock()
	if jr == nil {
		http.Error(w, "join request not found or expired", http.StatusNotFound)
		return
	}
	s.joins.mu.Lock()
	name, source, brokerOnly, gpuNode := jr.Name, jr.TailnetIP, jr.BrokerOnly, jr.GPUNode
	s.joins.mu.Unlock()
	if s.opts.IssueWorkerBootstrap == nil && !brokerOnly {
		http.Error(w, "control plane is missing worker enrollment credentials; rerun `grove install --role control-plane`", http.StatusServiceUnavailable)
		return
	}
	if s.opts.AccessStore == nil {
		http.Error(w, "control plane is missing device credential storage; rerun `grove install --role control-plane`", http.StatusServiceUnavailable)
		return
	}
	// The broker credential is bound to the machine that asked: the address its request came
	// from (checked against the connection then) and the Tailscale node at that address now.
	bind := Binding{IP: source}
	nodeName := ""
	if id, ok := s.identifyPeer(r.Context(), source); ok {
		bind.Node, nodeName = id.StableID, id.Node
	}
	if why, err := s.joinReplaces(r.Context(), name, bind.IP, bind.Node); why != "" && r.URL.Query().Get("replace") != "true" {
		from := source
		if nodeName != "" {
			from += " (" + nodeName + ")"
		}
		if err != nil {
			s.log.Warn("join: cannot list Orchard workers to check the name is free; refusing without replace", "name", name, "err", err)
			http.Error(w, fmt.Sprintf("cannot check whether worker %q already exists (Orchard is unreachable). Retry, or approve with `grove join approve %s --replace` if you are sure the request from %s is that Mac", name, code, from), http.StatusBadGateway)
			return
		}
		if why == joinReplaceLiveWorker {
			s.log.Warn("join: refusing to approve a request under a running worker's name from that worker's own address", "name", name, "from", from)
			http.Error(w, fmt.Sprintf("worker %q is running: its broker read its entries within the last %s from %s, and this request comes from that same address. The address says which machine asks, not who on it: `grove setup` run again by the worker's user, another process on that Mac, or a VM behind its address. Approving hands the asker that worker's name and its jobs' credentials. If you ran `grove setup` on that Mac just now, approve with `grove join approve %s --replace`", name, brokerLiveWindow, from, code), http.StatusConflict)
			return
		}
		s.log.Warn("join: refusing to approve a request for an existing worker's name from a machine its broker credential is not bound to", "name", name, "from", from)
		http.Error(w, fmt.Sprintf("worker %q already exists and its broker credential is not bound to the machine asking, %s. Approving hands that machine the worker's name and its jobs' credentials. If it is the same Mac (it enrolled before credentials were bound, or its tailnet address changed) or its replacement, approve with `grove join approve %s --replace`", name, from, code), http.StatusConflict)
		return
	}
	s.joins.mu.Lock()
	if jr.Denied {
		s.joins.mu.Unlock()
		http.Error(w, "join request not found or expired", http.StatusNotFound)
		return
	}
	if jr.Approved {
		name := jr.Name
		s.joins.mu.Unlock()
		s.writeJSON(w, http.StatusOK, map[string]string{"status": "approved", "name": name})
		return
	}
	if jr.Approving {
		s.joins.mu.Unlock()
		http.Error(w, "join approval already in progress", http.StatusConflict)
		return
	}
	jr.Approving = true
	s.joins.mu.Unlock()
	var token, clientToken string
	var principal Principal
	if !brokerOnly {
		var err error
		token, err = s.opts.IssueWorkerBootstrap(r.Context(), jr.Name)
		if err != nil {
			s.joins.mu.Lock()
			jr.Approving = false
			s.joins.mu.Unlock()
			s.writeError(w, http.StatusBadGateway, errors.New("issue worker credential"))
			return
		}
		clientToken, principal, err = s.opts.AccessStore.IssueJoined(jr.Name, []string{ScopeRead, ScopeBuild, ScopeAgent, SnoozeScope(jr.Name)})
		if err != nil {
			s.joins.mu.Lock()
			jr.Approving = false
			s.joins.mu.Unlock()
			s.writeError(w, http.StatusInternalServerError, errors.New("issue device credential"))
			return
		}
	}
	revokeClient := func() {
		if principal.ID != "" {
			_ = s.opts.AccessStore.Revoke(principal.ID)
		}
	}
	role := ""
	if gpuNode {
		role = RoleGPUNode
	}
	brokerToken, brokerPrincipal, err := s.opts.AccessStore.IssueJoinedBoundRole(jr.Name, []string{ScopeBroker}, bind, role)
	if err != nil {
		revokeClient()
		s.joins.mu.Lock()
		jr.Approving = false
		s.joins.mu.Unlock()
		s.writeError(w, http.StatusInternalServerError, errors.New("issue broker credential"))
		return
	}
	s.joins.mu.Lock()
	if time.Now().After(jr.ExpiresAt) {
		jr.Approving = false
		delete(s.joins.byID, jr.ID)
		s.joins.mu.Unlock()
		revokeClient()
		_ = s.opts.AccessStore.Revoke(brokerPrincipal.ID)
		http.Error(w, "join request expired during approval", http.StatusGone)
		return
	}
	jr.BootstrapToken = token
	jr.ClientToken = clientToken
	jr.DeviceID = principal.ID
	jr.BrokerToken = brokerToken
	jr.BrokerDeviceID = brokerPrincipal.ID
	jr.Approving = false
	jr.Approved = true
	jr.ApprovedAt = time.Now()
	jr.ExpiresAt = time.Now().Add(30 * time.Minute)
	s.joins.mu.Unlock()
	// Only here does a worker an emergency cutoff severed come back: a fresh `grove setup` on the
	// machine, approved by the operator.
	s.restoreAfterCutoff(r.Context(), name)
	s.log.Info("join: approved; broker credential bound to the joining machine", "name", name, "ip", bind.IP, "node", bind.Node, "nodeName", nodeName, "brokerOnly", brokerOnly, "gpuNode", gpuNode, "by", principalFromContext(r.Context()).ID)
	s.writeJSON(w, http.StatusOK, map[string]string{"status": "approved", "name": jr.Name})
}

// handleDenyJoinRequest refuses a pending join: the request stays briefly so the joiner's poll
// answers 403 "denied", never issues a credential, and drops off the pending list. Operator scope
// only (see requiredScope). An approved or mid-approval request is past denying (409); revoke its
// credential instead.
func (s *Server) handleDenyJoinRequest(w http.ResponseWriter, r *http.Request) {
	code := strings.ToUpper(r.PathValue("code"))
	s.joins.mu.Lock()
	defer s.joins.mu.Unlock()
	var jr *joinRequest
	for _, candidate := range s.joins.byID {
		if candidate.Code == code && !candidate.Denied && time.Now().Before(candidate.ExpiresAt) {
			jr = candidate
			break
		}
	}
	if jr == nil {
		http.Error(w, "join request not found or expired", http.StatusNotFound)
		return
	}
	if jr.Approved || jr.Approving {
		http.Error(w, "join request is already approved or being approved; it can no longer be denied", http.StatusConflict)
		return
	}
	jr.Denied = true
	jr.ExpiresAt = time.Now().Add(joinDeniedKeep)
	s.log.Info("join: denied", "name", jr.Name, "ip", jr.TailnetIP, "brokerOnly", jr.BrokerOnly, "gpuNode", jr.GPUNode, "by", principalFromContext(r.Context()).ID)
	s.writeJSON(w, http.StatusOK, map[string]string{"status": "denied", "name": jr.Name})
}

// pendingJoin is what an operator needs to recognise a Mac that is waiting to be let in, and the
// code that lets them do it. It deliberately never carries the request's ID or secret: those two
// are the worker's own proof of identity when it polls, and an operator never needs them.
type pendingJoin struct {
	Code string `json:"code"`
	Name string `json:"name"`
	// TailnetIP is the address the request came from (checked against the connection, never just
	// claimed), and Node the MagicDNS name Tailscale gives the machine at that address, when it
	// can: what tells an operator which machine is really asking, whatever name it sent.
	TailnetIP string    `json:"tailnetIp"`
	Node      string    `json:"node,omitempty"`
	ExpiresAt time.Time `json:"expiresAt"`
	// BrokerOnly marks a request for a broker credential alone (the control plane's own worker).
	BrokerOnly bool `json:"brokerOnly,omitempty"`
	// GPUNode marks a request from a machine joining as a GPU node.
	GPUNode bool `json:"gpuNode,omitempty"`
	// ReplacesWorker says approving needs `grove join approve CODE --replace`, and ReplaceReason
	// why: "other-machine" (a worker by this name exists and its broker credential is not bound to
	// the machine asking) or "live-worker" (it is, and that worker's broker is running there).
	ReplacesWorker bool   `json:"replacesWorker,omitempty"`
	ReplaceReason  string `json:"replaceReason,omitempty"`
}

// handleListPendingJoins lists the Macs currently waiting for approval, oldest first, so an
// operator can approve one from the UI instead of reading the code off the joining Mac's terminal
// and retyping it into `grove join approve`. Operator scope only (see requiredScope): holding a
// code is equivalent to being able to approve it.
func (s *Server) handleListPendingJoins(w http.ResponseWriter, r *http.Request) {
	now := time.Now()
	out := []pendingJoin{}
	s.joins.mu.Lock()
	for id, jr := range s.joins.byID {
		if now.After(jr.ExpiresAt) {
			delete(s.joins.byID, id)
			continue
		}
		if jr.Approved || jr.Approving || jr.Denied {
			continue
		}
		out = append(out, pendingJoin{Code: jr.Code, Name: jr.Name, TailnetIP: jr.TailnetIP, ExpiresAt: jr.ExpiresAt.UTC(), BrokerOnly: jr.BrokerOnly, GPUNode: jr.GPUNode})
	}
	s.joins.mu.Unlock()
	for i := range out {
		node := ""
		if id, ok := s.identifyPeer(r.Context(), out[i].TailnetIP); ok {
			out[i].Node, node = id.Node, id.StableID
		}
		// An Orchard that can't be listed also needs --replace at approval; say so here too.
		out[i].ReplaceReason, _ = s.joinReplaces(r.Context(), out[i].Name, out[i].TailnetIP, node)
		out[i].ReplacesWorker = out[i].ReplaceReason != ""
	}
	// Map iteration is random, so sort: every pending request has the same TTL, which makes
	// expiry order arrival order, and a list that reorders itself under a 5s poll is unusable.
	sort.Slice(out, func(i, j int) bool {
		if out[i].ExpiresAt.Equal(out[j].ExpiresAt) {
			return out[i].Code < out[j].Code
		}
		return out[i].ExpiresAt.Before(out[j].ExpiresAt)
	})
	s.writeJSON(w, http.StatusOK, out)
}

package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/gm2211/grove/internal/cutoff"
	"github.com/gm2211/grove/internal/dispatch"
	"github.com/gm2211/grove/internal/fleet"
	"github.com/gm2211/grove/internal/nomad"
)

// CutoffConfirmation is the text POST /emergency/cutoff's body must carry in Confirm, so no
// stray request, retry or misread button pulls the kill switch.
const CutoffConfirmation = "CUT OFF"

// cutoffPauseBy is the operator pause reason (snooze.Operator.By) a cutoff leaves on each worker.
const cutoffPauseBy = "emergency-cutoff"

// CutoffRequest is POST /emergency/cutoff's body.
type CutoffRequest struct {
	// Confirm must be CutoffConfirmation.
	Confirm string `json:"confirm"`
	// Reason is a free-text note kept in the record (why the operator pulled it).
	Reason string `json:"reason,omitempty"`
}

// CloudNodeSeverer is what the cutoff needs of the cloud-node tunnels (*cloudnode.Manager).
type CloudNodeSeverer interface {
	Sever(now time.Time) ([]string, error)
}

// CloudNodeMeta is the Nomad client meta key a cloud node sets (gpunode.CloudNodeMetaKey): the
// cutoff drains such a node.
const CloudNodeMeta = "grove_cloud_node"

// CutoffReport is what a cutoff did. Every step runs even when an earlier one failed; Errors
// lists what didn't work, and a re-run (the request is idempotent) retries it.
type CutoffReport struct {
	Cutoff cutoff.State `json:"cutoff"`
	// RevokedCredentials are the device credentials revoked (id and name, never a token).
	RevokedCredentials []RevokedCredential `json:"revokedCredentials"`
	// SeveredRequests is how many in-flight API requests of those credentials were ended.
	SeveredRequests   int      `json:"severedRequests"`
	DroppedJoins      int      `json:"droppedJoins"`
	CanceledJobs      []string `json:"canceledJobs"`
	RevokedNodeTokens int      `json:"revokedNodeTokens"`
	DrainedNodes      []string `json:"drainedNodes"`
	DeletedVMs        []string `json:"deletedVMs"`
	PausedWorkers     []string `json:"pausedWorkers"`
	// SeveredCloudNodes are the cloud nodes whose tunnel was closed (internal/cloudnode).
	SeveredCloudNodes []string `json:"severedCloudNodes,omitempty"`
	Errors            []string `json:"errors,omitempty"`
	// Remaining is what the control plane cannot revoke by itself, for the operator to know.
	Remaining []string `json:"remaining,omitempty"`
}

// RevokedCredential names a credential a cutoff revoked.
type RevokedCredential struct {
	ID     string   `json:"id"`
	Name   string   `json:"name"`
	Scopes []string `json:"scopes"`
}

// CutoffStatus is GET /emergency/cutoff's answer.
type CutoffStatus struct {
	cutoff.State
	// Engaged is whether a cutoff is in force (some severed worker is not enrolled again).
	Engaged bool `json:"engaged"`
	// Confirm is the text POST must carry, so a client can show it.
	Confirm string `json:"confirm"`
}

func (s *Server) handleCutoffStatus(w http.ResponseWriter, _ *http.Request) {
	if s.opts.Cutoff == nil {
		http.Error(w, "the emergency cutoff is not configured on this control plane", http.StatusServiceUnavailable)
		return
	}
	st := s.opts.Cutoff.Status()
	s.writeJSON(w, http.StatusOK, CutoffStatus{State: st, Engaged: st.Engaged(), Confirm: CutoffConfirmation})
}

// handleEngageCutoff is the emergency kill switch: it severs every node from the control plane
// and the control plane from every node, so that each one has to be enrolled again on the
// machine itself. In order (the record first, so every gate holds before anything is revoked):
//
//  1. record the cutoff (internal/cutoff): the fleet reconciler stops seeing the workers, and
//     resume, Tailscale identity and Enrol refuse them;
//  2. drop every join request, approved or not, and every keychain password waiting for a broker;
//  3. revoke every node credential (AccessStore.RevokeForCutoff) and end their requests in flight;
//  4. cancel every pending or running job (its broker entries go with it);
//  5. revoke every VM's Nomad ACL token and drain every VM's Nomad node;
//  6. pause every Orchard worker (with an operator pause reason) and delete every VM.
//
// The operator token and operator-issued credentials that are no node's keep working, so the
// operator (and Argos) can watch and re-admit machines.
func (s *Server) handleEngageCutoff(w http.ResponseWriter, r *http.Request) {
	if s.opts.Cutoff == nil {
		http.Error(w, "the emergency cutoff is not configured on this control plane", http.StatusServiceUnavailable)
		return
	}
	var in CutoffRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxSmallBody)).Decode(&in); err != nil {
		http.Error(w, "invalid JSON body: "+err.Error(), http.StatusBadRequest)
		return
	}
	if in.Confirm != CutoffConfirmation {
		http.Error(w, fmt.Sprintf("refusing: to cut every node off, send {\"confirm\": %q}", CutoffConfirmation), http.StatusBadRequest)
		return
	}
	if len(in.Reason) > 500 {
		http.Error(w, "reason: at most 500 characters", http.StatusBadRequest)
		return
	}
	// The cutoff must finish even if the caller hangs up: a half-done cutoff is the worst state.
	ctx := context.WithoutCancel(r.Context())
	by := principalFromContext(r.Context()).ID
	report := s.engageCutoff(ctx, by, in.Reason, time.Now())
	if report == nil {
		http.Error(w, "could not record the cutoff; nothing was revoked", http.StatusInternalServerError)
		return
	}
	s.writeJSON(w, http.StatusOK, report)
}

func (s *Server) engageCutoff(ctx context.Context, by, reason string, now time.Time) *CutoffReport {
	report := &CutoffReport{RevokedCredentials: []RevokedCredential{}, CanceledJobs: []string{}, DrainedNodes: []string{}, DeletedVMs: []string{}, PausedWorkers: []string{}}
	fail := func(step string, err error) {
		report.Errors = append(report.Errors, step+": "+err.Error())
		s.log.Error("cutoff: step failed", "step", step, "err", err)
	}

	// GPU nodes run a Nomad client of their own with no VM: noted before their credentials are
	// revoked, so step 5 drains them too.
	gpuNodes := map[string]bool{}
	if s.opts.AccessStore != nil {
		gpuNodes = s.opts.AccessStore.GPUNodeNames()
	}
	// Who is a node: every Orchard worker, and every machine a node credential is named after.
	var workers []string
	orchardWorkers, err := s.orchard.ListWorkers(ctx)
	if err != nil {
		fail("list Orchard workers", err)
	}
	for _, ow := range orchardWorkers {
		workers = append(workers, ow.Name)
	}
	// A client Mac's join credentials are revoked too (step 3), but only a worker is severed: a
	// client's way back is the same `grove setup`, and nothing of grove's runs on it to gate.
	var severed []cutoff.Worker
	if s.opts.AccessStore != nil {
		for _, c := range s.opts.AccessStore.List() {
			if c.RevokedAt == nil && slices.Contains(c.Scopes, ScopeBroker) {
				w := cutoff.Worker{Name: c.Name}
				if c.BoundIP != "" || c.BoundNode != "" {
					w.Bindings = []cutoff.Binding{{IP: c.BoundIP, Node: c.BoundNode}}
				}
				severed = append(severed, w)
				workers = append(workers, c.Name)
			}
		}
	}
	for _, name := range workers {
		severed = append(severed, cutoff.Worker{Name: name})
	}
	// 1. The record, before anything else: if it can't be written, stop with nothing revoked
	// rather than revoke what the gates then don't hold.
	if err := s.opts.Cutoff.Engage(now, by, reason, severed); err != nil {
		s.log.Error("cutoff: cannot record the cutoff; nothing revoked", "err", err)
		return nil
	}
	s.log.Warn("cutoff: EMERGENCY CUTOFF ENGAGED", "by", by, "reason", reason, "workers", len(s.opts.Cutoff.Status().Workers))

	// 1b. Cloud nodes: every tunnel closed now, so a node's Nomad client reaches nothing at home,
	// and every node severed until an operator adds it again (`grove cloud add`). Their names join
	// the drain in step 5.
	if s.opts.CloudNodes != nil {
		names, err := s.opts.CloudNodes.Sever(now)
		if err != nil {
			fail("sever cloud nodes", err)
		}
		for _, n := range names {
			gpuNodes[n] = true
		}
		report.SeveredCloudNodes = append([]string{}, names...)
	}

	// 2. Nothing half-joined survives: an approved request still holds credentials to collect.
	s.joins.mu.Lock()
	report.DroppedJoins = len(s.joins.byID)
	s.joins.byID = map[string]*joinRequest{}
	s.joins.mu.Unlock()
	s.keychainUnlocks.mu.Lock()
	s.keychainUnlocks.m = nil
	s.keychainUnlocks.mu.Unlock()

	// 3. Credentials, then whatever they still hold open.
	revokedIDs := map[string]bool{}
	if s.opts.AccessStore != nil {
		revoked, err := s.opts.AccessStore.RevokeForCutoff(workers)
		if err != nil {
			fail("revoke node credentials", err)
		}
		for _, c := range revoked {
			revokedIDs[c.ID] = true
			report.RevokedCredentials = append(report.RevokedCredentials, RevokedCredential{ID: c.ID, Name: c.Name, Scopes: c.Scopes})
		}
	}
	report.SeveredRequests = s.live.sever(func(principal string) bool { return revokedIDs[principal] })

	// 4. Jobs: a cancelled job's broker entries are dropped, so no worker can be handed a token.
	if s.dispatch != nil {
		jobs, err := s.dispatch.List(ctx)
		if err != nil {
			fail("list jobs", err)
		}
		for _, j := range jobs {
			if j.Status != dispatch.StatusPending && j.Status != dispatch.StatusRunning {
				continue
			}
			if err := s.dispatch.Cancel(ctx, j.ID); err != nil {
				fail("cancel job "+j.ID, err)
				continue
			}
			report.CanceledJobs = append(report.CanceledJobs, j.ID)
		}
	}

	// 5. Nomad: no VM keeps a token to read the cluster, and no VM node takes work.
	var vmNames map[string]bool
	vms, vmErr := s.orchard.ListVMs(ctx)
	if vmErr != nil {
		fail("list Orchard VMs", vmErr)
	} else {
		vmNames = make(map[string]bool, len(vms))
		for _, vm := range vms {
			vmNames[vm.Name] = true
		}
	}
	if s.nomad != nil {
		if tokens, ok := nomad.AsNodeTokens(s.nomad); ok {
			list, err := tokens.ListNodeTokens(ctx)
			if err != nil {
				fail("list Nomad node tokens", err)
			}
			for _, t := range list {
				if err := tokens.RevokeNodeToken(ctx, t.AccessorID); err != nil {
					fail("revoke Nomad node token "+t.Name, err)
					continue
				}
				report.RevokedNodeTokens++
			}
		}
		nodes, err := s.nomad.ListNodes(ctx)
		if err != nil {
			fail("list Nomad nodes", err)
		}
		for _, n := range nodes {
			// The control plane's own sandbox-host client is not a VM and is not drained; a GPU
			// node is drained like a VM.
			if n.Meta["vm"] == "" && !vmNames[n.Name] && !gpuNodes[n.Name] && n.Meta[GPUNodeMeta] == "" && n.Meta[CloudNodeMeta] == "" {
				continue
			}
			if err := s.nomad.DrainNode(ctx, n.ID, true, time.Second); err != nil {
				fail("drain Nomad node "+n.Name, err)
				continue
			}
			report.DrainedNodes = append(report.DrainedNodes, n.Name)
		}
	}

	// 6. Orchard: pause every worker (a reason on record, so nothing resumes it), delete every VM.
	for _, ow := range orchardWorkers {
		if err := s.pauseForCutoff(ctx, ow.Name, now); err != nil {
			fail("pause worker "+ow.Name, err)
			continue
		}
		report.PausedWorkers = append(report.PausedWorkers, ow.Name)
	}
	for _, vm := range vms {
		if err := fleet.RemoveVM(ctx, fleet.Remover{Orchard: s.orchard, Log: s.log}, fleet.VMRemoval{
			Name: vm.Name, Reason: "emergency cutoff", Exception: fleet.ExceptCutoff,
		}); err != nil {
			fail("delete VM "+vm.Name, err)
			continue
		}
		report.DeletedVMs = append(report.DeletedVMs, vm.Name)
	}

	sort.Strings(report.CanceledJobs)
	sort.Strings(report.DrainedNodes)
	sort.Strings(report.DeletedVMs)
	sort.Strings(report.PausedWorkers)
	report.Remaining = []string{
		"Each worker's Orchard account stays on the controller (grove's Orchard login cannot delete accounts); a severed worker that reconnects with it is hidden from the fleet reconciler and gets no VM until it is enrolled again.",
		"A VM that could not be deleted keeps its Nomad certificate until it expires (at most 24h); it gets no new one, no token and no work.",
	}
	report.Cutoff = s.opts.Cutoff.Status()
	s.log.Warn("cutoff: done", "revoked", len(report.RevokedCredentials), "severedRequests", report.SeveredRequests,
		"canceledJobs", len(report.CanceledJobs), "deletedVMs", len(report.DeletedVMs), "pausedWorkers", len(report.PausedWorkers), "errors", len(report.Errors))
	return report
}

// pauseForCutoff pauses worker in Orchard with an operator reason on record (snooze.Store's rule:
// the pause bit is set iff a reason is), holding the worker's pause lock throughout.
func (s *Server) pauseForCutoff(ctx context.Context, worker string, now time.Time) error {
	defer s.opts.Pauses.Lock(worker)()
	if s.opts.Pauses != nil {
		if err := s.opts.Pauses.SetOperator(worker, cutoffPauseBy, now); err != nil {
			return err
		}
	}
	return s.orchard.PauseWorker(ctx, worker)
}

// restoreAfterCutoff runs when join approval let a severed worker back in: it marks it restored
// and, when the cutoff's pause is the only reason it is paused, resumes it (resume first, then
// clear the reason, so a failed resume leaves a reason behind, never a pause without one).
func (s *Server) restoreAfterCutoff(ctx context.Context, worker string) {
	restored, err := s.opts.Cutoff.Restore(worker, time.Now())
	if err != nil {
		s.log.Error("cutoff: cannot record that a worker was enrolled again; it stays cut off", "worker", worker, "err", err)
		return
	}
	if !restored {
		return
	}
	s.log.Warn("cutoff: worker enrolled again after an emergency cutoff", "worker", worker)
	if s.opts.Pauses == nil {
		return
	}
	defer s.opts.Pauses.Lock(worker)()
	e := s.opts.Pauses.Get(worker)
	if e.Operator == nil || e.Operator.By != cutoffPauseBy || e.Snooze != nil || e.Health != nil {
		return
	}
	if err := s.orchard.ResumeWorker(ctx, worker); err != nil {
		s.log.Warn("cutoff: could not resume a re-enrolled worker; resume it with `grove worker resume`", "worker", worker, "err", err)
		return
	}
	if err := s.opts.Pauses.ClearOperatorAndHealth(worker); err != nil {
		s.log.Warn("cutoff: resumed a re-enrolled worker but could not clear its pause reason", "worker", worker, "err", err)
	}
}

// errCutoffSevered is handleWorkerResume's answer for a worker a cutoff severed.
func errCutoffSevered(worker string) error {
	return errors.New(strings.TrimSpace(fmt.Sprintf("worker %s was cut off by an emergency cutoff: it comes back only by running `grove setup` on that Mac and approving its join", worker)))
}

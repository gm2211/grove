package dispatch

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"time"

	"github.com/gm2211/grove/internal/privatejob"
)

// Private is JobRequest.Private: a private job (docs/PRIVATE-JOBS.md). Model names one of the
// pool's privateModels; Ticket (privatejob.TicketRE) names the job's key; Input is the caller's
// words as one sealed frame (privatejob.Seal, direction In, frame 0) and Key the key it is sealed
// under. Key and Input go into privatejob.Keys, in memory only, and nowhere else: not the dispatch
// payload, not meta, not the job record (withoutPrivateSecrets), not an API answer.
type Private struct {
	Model  string `json:"model"`
	Ticket string `json:"ticket"`
	Input  string `json:"input,omitempty"`
	Key    []byte `json:"key,omitempty"`
}

// PrivatePayload is a private job's whole dispatch payload: a fixed line, since Nomad's sealed
// template requires one and the job's input travels through privatejob.Keys instead.
const PrivatePayload = "# grove private job: its input and key are in grove serve's memory, never here\n"

// Dispatch meta a private job carries: only its ticket and model, which are bookkeeping.
const (
	metaPrivateTicket = "private_ticket"
	metaPrivateModel  = "private_model"
	metaPrivateServer = "private_server"
)

// privateRequest is what privatejob.Admit is told about req.
func privateRequest(req JobRequest) privatejob.Request {
	p := req.Private
	return privatejob.Request{
		Script:      req.Script != "",
		Repo:        req.Repo != "" || req.Ref != "",
		Env:         len(req.Env) > 0,
		Meta:        len(req.Meta) > 0,
		Secrets:     len(req.Secrets) > 0,
		Credentials: len(req.Credentials) > 0,
		Environment: req.Environment != nil,
		Xcode:       req.Xcode,
		GPU:         req.GPU != nil,
		RetryLost:   req.RetryLost != nil && *req.RetryLost,
		TicketOK:    privatejob.TicketRE.MatchString(p.Ticket),
		KeyOK:       len(p.Key) == privatejob.KeySize,
		InputOK:     privatejob.KeepOutput(p.Input),
	}
}

// privatePool is what privatejob.Admit is told about the pool req names.
func (s *service) privatePool(req JobRequest) privatejob.Pool {
	pc, ok := s.pools[req.Pool]
	return privatejob.Pool{
		Exists:     ok,
		Offline:    ok && pc.Isolated && pc.Offline,
		MacOS:      ok && pc.OS == "darwin",
		ModelKnown: ok && slices.Contains(pc.PrivateModels, req.Private.Model),
	}
}

// privateModelRE is a model's name: fleet.yaml's privateModels lists them, and the guest helper
// finds the model's directory under it.
var privateModelRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

// requesterRE is a private job's requester: a label, never free text, since it is kept in the clear.
var requesterRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9:._-]{0,127}$`)

// ErrNoPrivateKeys: grove serve was started without a key store, so it can't take private jobs.
var ErrNoPrivateKeys = fmt.Errorf("dispatch: this control plane takes no private jobs")

// submitPrivate is Submit for a private job. It never places the job (the pool is a decision
// about trust), never reruns it, and keeps only bookkeeping: the record's Private holds the model
// and ticket, and Nomad gets PrivatePayload and those two names.
func (s *service) submitPrivate(ctx context.Context, req JobRequest) (*Job, bool, error) {
	if s.opts.PrivateKeys == nil {
		return nil, false, ErrNoPrivateKeys
	}
	if req.Kind != "" && req.Kind != KindShell {
		return nil, false, fmt.Errorf("dispatch: a private job's kind is %q (grove runs its own guest helper)", KindShell)
	}
	req.Kind = KindShell
	if req.IdempotencyKey != "" {
		return nil, false, fmt.Errorf("dispatch: a private job takes no idempotency key: its key is given out once, so a replay could only fail")
	}
	if !privateModelRE.MatchString(req.Private.Model) {
		return nil, false, fmt.Errorf("dispatch: a private job's model must be a plain name")
	}
	if r := privatejob.Admit(privateRequest(req), s.privatePool(req)); r != privatejob.OK {
		return nil, false, fmt.Errorf("dispatch: %s", r)
	}
	if !requesterRE.MatchString(req.Requester) {
		return nil, false, fmt.Errorf("dispatch: a private job's requester must be a plain label")
	}
	id, err := randomID()
	if err != nil {
		return nil, false, err
	}
	ticket := req.Private.Ticket
	if err := s.opts.PrivateKeys.PutWithInput(ticket, req.Private.Key, req.Private.Input); err != nil {
		return nil, false, fmt.Errorf("dispatch: %w", err)
	}
	clear(req.Private.Key)

	meta := map[string]string{
		"requester":       req.Requester,
		"artifact_prefix": artifactPrefix(id),
		"retry_lost":      "false",
		metaPrivateTicket: ticket,
		metaPrivateModel:  req.Private.Model,
		metaPrivateServer: s.pools[req.Pool].PrivateServer,
	}
	if t := req.Timeout.Duration(); t > 0 {
		meta["timeout_seconds"] = strconv.FormatFloat(t.Seconds(), 'f', 0, 64)
	}
	name := jobName(KindShell, req.Pool)
	res, err := s.dispatchNew(ctx, name, meta, []byte(PrivatePayload), id)
	if err != nil {
		s.opts.PrivateKeys.Drop(ticket)
		s.notDispatched(ctx, id, withoutPrivateSecrets(req), name, 0, err)
		return nil, false, fmt.Errorf("dispatch %s: %w", name, err)
	}
	f := false
	req.RetryLost = &f
	rec := &record{
		Job: Job{
			ID:          id,
			Request:     withoutCaller(withoutPrivateSecrets(req)),
			Status:      StatusPending,
			SubmittedAt: time.Now().UTC(),
		},
		NomadJobID: res.DispatchedJobID,
	}
	if err := s.store.put(rec); err != nil {
		s.opts.PrivateKeys.Drop(ticket)
		return nil, false, fmt.Errorf("dispatch: persist job %s: %w", id, err)
	}
	job := rec.Job
	return &job, true, nil
}

// withoutPrivateSecrets is the request a record keeps for a private job: its model and ticket,
// never its key or its input.
func withoutPrivateSecrets(req JobRequest) JobRequest {
	if req.Private == nil {
		return req
	}
	req.Private = &Private{Model: req.Private.Model, Ticket: req.Private.Ticket}
	return req
}

// dropPrivateKey forgets a private job's key and input, if Keys still holds them (a cancel
// before its runner took them).
func (s *service) dropPrivateKey(rec *record) {
	if s.opts.PrivateKeys != nil && rec.Request.Private != nil {
		s.opts.PrivateKeys.Drop(rec.Request.Private.Ticket)
	}
}

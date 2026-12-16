package server

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/gm2211/grove/internal/dispatch"
	"github.com/gm2211/grove/internal/joboutput"
	"github.com/gm2211/grove/internal/secrets"
)

// Redact at the HTTP boundary too, including records from older dispatchers.
func redactJob(job dispatch.Job) dispatch.Job {
	return dispatch.WithoutOutput(job)
}

// canReadJob mirrors handleCancelJob's ownership rule for reads: an operator sees every job, any
// other principal only the jobs it submitted itself. A job with no recorded submitter (dispatched
// before SubmittedBy existed, or with auth disabled) is operator-only.
func canReadJob(p Principal, job dispatch.Job) bool {
	if principalHasScope(p, ScopeOperator) {
		return true
	}
	return job.Request.SubmittedBy != "" && job.Request.SubmittedBy == p.ID
}

// handleListJobs lists jobs, filtered to the caller's own submissions unless it is an operator,
// with env values redacted (see redactJob).
func (s *Server) handleListJobs(w http.ResponseWriter, r *http.Request) {
	jobs, err := s.dispatch.List(r.Context())
	if err != nil {
		http.Error(w, "job operation failed; diagnostic output withheld", http.StatusBadGateway)
		return
	}
	principal := principalFromContext(r.Context())
	out := make([]dispatch.Job, 0, len(jobs))
	for _, job := range jobs {
		if canReadJob(principal, job) {
			out = append(out, redactJob(job))
		}
	}
	s.writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleSubmitJob(w http.ResponseWriter, r *http.Request) {
	var req dispatch.JobRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxJobBody))
	if err := dec.Decode(&req); err != nil {
		http.Error(w, "invalid JSON body: "+err.Error(), http.StatusBadRequest)
		return
	}
	principal := principalFromContext(r.Context())
	if !principalCanDispatchKind(principal, req.Kind) {
		http.Error(w, "device credential cannot dispatch this job kind", http.StatusForbidden)
		return
	}
	// Authorization for named secrets lives here, where the caller's identity is known; dispatch
	// only resolves names this check already let through.
	caller := secrets.Caller{ID: principal.ID, Tags: principal.Tags, Operator: principalHasScope(principal, ScopeOperator)}
	if len(req.Secrets) > 0 {
		if err := s.opts.Secrets.Authorize(req.Secrets, caller); err != nil {
			http.Error(w, err.Error(), http.StatusForbidden)
			return
		}
	}
	req.SubmittedBy = principal.ID
	// The same identity decides whether this job's clone may use the armed private-repo
	// credential (internal/gitauth's allow list). It is never taken from the request body, and a
	// submitter that isn't allowed is not refused: its job just gets no token.
	req.Caller = caller
	job, created, err := s.dispatch.Submit(r.Context(), req)
	if err != nil {
		s.writeError(w, http.StatusBadRequest, err)
		return
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	s.writeJSON(w, status, map[string]string{"id": job.ID})
}

func (s *Server) handleGetJob(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	job, err := s.dispatch.Get(r.Context(), id)
	if err != nil {
		if errors.Is(err, dispatch.ErrNotFound) {
			http.Error(w, "job not found", http.StatusNotFound)
			return
		}
		http.Error(w, "job operation failed; diagnostic output withheld", http.StatusBadGateway)
		return
	}
	if !canReadJob(principalFromContext(r.Context()), *job) {
		http.Error(w, "only the submitting device or an operator can read this job", http.StatusForbidden)
		return
	}
	s.writeJSON(w, http.StatusOK, redactJob(*job))
}

func (s *Server) handleCancelJob(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	principal := principalFromContext(r.Context())
	if !principalHasScope(principal, ScopeOperator) {
		job, err := s.dispatch.Get(r.Context(), id)
		if err != nil {
			if errors.Is(err, dispatch.ErrNotFound) {
				http.Error(w, "job not found", http.StatusNotFound)
				return
			}
			http.Error(w, "job operation failed; diagnostic output withheld", http.StatusBadGateway)
			return
		}
		if job.Request.SubmittedBy == "" || job.Request.SubmittedBy != principal.ID {
			http.Error(w, "only the submitting device or an operator can cancel this job", http.StatusForbidden)
			return
		}
	}
	if err := s.dispatch.Cancel(r.Context(), id); err != nil {
		if errors.Is(err, dispatch.ErrNotFound) {
			http.Error(w, "job not found", http.StatusNotFound)
			return
		}
		http.Error(w, "job operation failed; diagnostic output withheld", http.StatusBadGateway)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// UpdateJobCredentialsRequest is PUT /jobs/{id}/credentials.
type UpdateJobCredentialsRequest struct {
	Credentials []dispatch.Credential `json:"credentials"`
}

// handleUpdateJobCredentials puts fresh tokens behind a running job's credential placeholders:
// the submitter refreshing a token before it expires, or sending its tokens again after a
// control-plane restart. Like cancel, only the submitting device or an operator may.
func (s *Server) handleUpdateJobCredentials(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	principal := principalFromContext(r.Context())
	if !principalHasScope(principal, ScopeOperator) {
		job, err := s.dispatch.Get(r.Context(), id)
		if err != nil {
			if errors.Is(err, dispatch.ErrNotFound) {
				http.Error(w, "job not found", http.StatusNotFound)
				return
			}
			http.Error(w, "job operation failed; diagnostic output withheld", http.StatusBadGateway)
			return
		}
		if job.Request.SubmittedBy == "" || job.Request.SubmittedBy != principal.ID {
			http.Error(w, "only the submitting device or an operator can update this job's credentials", http.StatusForbidden)
			return
		}
	}
	var req UpdateJobCredentialsRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxCredentialsBody)).Decode(&req); err != nil {
		http.Error(w, "invalid JSON body: "+err.Error(), http.StatusBadRequest)
		return
	}
	if err := s.dispatch.UpdateCredentials(r.Context(), id, req.Credentials); err != nil {
		switch {
		case errors.Is(err, dispatch.ErrNotFound):
			http.Error(w, "job not found", http.StatusNotFound)
		case errors.Is(err, dispatch.ErrJobEnded):
			http.Error(w, "job has ended", http.StatusConflict)
		default:
			s.writeError(w, http.StatusBadRequest, err)
		}
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// Keep old URLs fail-closed for all principals. Never look up a job, open
// a stream or reach the artifact store, even for historical output.
func denyJobOutput(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	http.Error(w, joboutput.ErrDisabled.Error(), http.StatusForbidden)
}

// safeArtifactPath reports whether p is a relative artifact path with no "." or ".." segment,
// no leading "/", and no empty segment (so "a//b" can't alias "a/b" in the store).
func safeArtifactPath(p string) bool {
	if p == "" || strings.HasPrefix(p, "/") || strings.Contains(p, "\\") {
		return false
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
	}
	return true
}

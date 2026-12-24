package server

import (
	"encoding/json"
	"net/http"

	"github.com/gm2211/grove/internal/privatejob"
)

// A private job's key and sealed input wait in grove serve's memory (privatejob.Keys) until the
// job's runner takes them, once (docs/PRIVATE-JOBS.md):
//
//	POST /api/v1/private/take {"ticket": "<64 hex>"} → {"key": "<base64>", "input": "gpj1:…"}
//
// The route is operator-only (requiredScope): the runner is `grove sandbox run` on the control
// plane, under the control plane's own config. A ticket answers once; every later ask, an unknown
// ticket and an expired one get the same 404, so the answer says nothing about which it was.
// Nothing here logs the key, the input, or even the ticket.

// PrivateTakeRequest is the body of POST /private/take.
type PrivateTakeRequest struct {
	Ticket string `json:"ticket"`
}

// PrivateTakeResponse is its answer.
type PrivateTakeResponse struct {
	Key   []byte `json:"key"`
	Input string `json:"input"`
}

func (s *Server) handlePrivateTake(w http.ResponseWriter, r *http.Request) {
	if s.opts.PrivateKeys == nil {
		http.Error(w, "this control plane takes no private jobs", http.StatusServiceUnavailable)
		return
	}
	var in PrivateTakeRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil || !privatejob.TicketRE.MatchString(in.Ticket) {
		http.Error(w, "the body must be {\"ticket\": <64 lowercase hex>}", http.StatusBadRequest)
		return
	}
	key, input, ok := s.opts.PrivateKeys.TakeWithInput(in.Ticket)
	if !ok {
		http.Error(w, "no key waits under that ticket", http.StatusNotFound)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	s.writeJSON(w, http.StatusOK, PrivateTakeResponse{Key: key, Input: input})
	clear(key)
}

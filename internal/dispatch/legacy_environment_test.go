package dispatch

import (
	"context"
	"encoding/json"
	"time"
)

// seedLegacyEnvironment constructs a pre-isolation-policy record using the existing
// environment validators. It is test-only: production admission never accepts shared builds.
func (s *service) seedLegacyEnvironment(ctx context.Context, req JobRequest) (*Job, bool, error) {
	if err := validate(req); err != nil {
		return nil, false, err
	}
	req, err := s.pinEnvironment(ctx, req)
	if err != nil {
		return nil, false, err
	}
	image, err := s.taskImage(req)
	if err != nil {
		return nil, false, err
	}
	meta := map[string]string{"requester": req.Requester}
	if image != "" {
		meta["task_image"] = image
	}
	if req.Meta != nil {
		raw, _ := json.Marshal(req.Meta)
		meta["grove_meta_json"] = string(raw)
	}
	if req.Environment != nil && req.Environment.Toolchain != nil {
		meta["toolchain_json"] = req.Environment.Toolchain.canonical()
		meta["toolchain_hash"] = req.Environment.Toolchain.hash()
	}
	payload, err := encodePayload(req.Kind, Payload{Script: req.Script})
	if err != nil {
		return nil, false, err
	}
	res, err := s.nomad.Dispatch(ctx, jobNameFor(req, req.Pool), meta, payload)
	if err != nil {
		return nil, false, err
	}
	id, _ := randomID()
	rec := &record{Job: Job{ID: id, Request: req, Status: StatusPending, SubmittedAt: time.Now().UTC()}, NomadJobID: res.DispatchedJobID}
	if err := s.store.put(rec); err != nil {
		return nil, false, err
	}
	return &rec.Job, true, nil
}

package server

import "github.com/gm2211/grove/internal/nomadprobe"

// NomadProber is what runs a worker's test job (*nomadprobe.Prober). Request starts the run for
// the id on the first call and answers its progress or final result on later ones; it never
// reruns an answered id.
type NomadProber interface {
	Request(worker, id string) nomadprobe.Result
}

// observeProbeRequest handles WorkerRequestHeader's `probe=<id>` for worker, whose bound broker
// credential made the poll (the only kind that gets here). The worker is named by that
// credential, never by the request: the control plane tests only that worker's own VMs.
func (s *Server) observeProbeRequest(id, worker string) *nomadprobe.Result {
	if id == "" {
		return nil
	}
	if s.opts.NomadProbe == nil {
		return &nomadprobe.Result{ID: id, Done: true, Refused: true, Note: "this control plane does not run test jobs"}
	}
	res := s.opts.NomadProbe.Request(worker, id)
	return &res
}

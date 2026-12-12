package server

import (
	"context"
	"errors"
	"net/http"
	"sort"
	"time"

	"github.com/gm2211/grove/internal/compute"
	"github.com/gm2211/grove/internal/dispatch"
)

// ComputeResponse is the body of GET /compute: every GPU a job can ask for, and how busy each GPU
// pool is, so a caller (Argos, `grove compute`, the MCP grove_compute tool) can choose what to ask
// for. It names workers, pools and hardware, never a job or who submitted one.
type ComputeResponse struct {
	// Offers are the places a GPU job can run, one per GPU pool per worker with that GPU
	// (fleet.Spec.ComputeOffers). usableMemoryMiB is what minMemoryGiB is checked against.
	Offers []compute.Offer `json:"offers"`
	// Pools are the GPU pools with their job counts.
	Pools     []ComputePool `json:"pools"`
	FetchedAt time.Time     `json:"fetchedAt"`
}

// ComputePool is one GPU pool in ComputeResponse.
type ComputePool struct {
	Name    string          `json:"name"`
	Backend compute.Backend `json:"backend"`
	Running int             `json:"running"`
	Pending int             `json:"pending"`
}

func (s *Server) handleCompute(w http.ResponseWriter, r *http.Request) {
	if s.opts.Compute == nil {
		s.writeError(w, http.StatusServiceUnavailable, errors.New("this control plane has no compute catalog"))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	offers, err := s.opts.Compute(ctx)
	if err != nil {
		s.writeError(w, http.StatusBadGateway, err)
		return
	}
	resp := ComputeResponse{Offers: offers, FetchedAt: time.Now().UTC()}
	if resp.Offers == nil {
		resp.Offers = []compute.Offer{}
	}
	pools := map[string]*ComputePool{}
	for _, o := range offers {
		if pools[o.Pool] == nil {
			pools[o.Pool] = &ComputePool{Name: o.Pool, Backend: o.GPU.Backend}
		}
	}
	if len(pools) > 0 {
		if jobs, err := s.dispatch.List(ctx); err == nil {
			for _, j := range jobs {
				p := pools[j.Request.Pool]
				if p == nil {
					continue
				}
				switch j.Status {
				case dispatch.StatusRunning:
					p.Running++
				case dispatch.StatusPending:
					p.Pending++
				}
			}
		}
	}
	resp.Pools = []ComputePool{}
	for _, p := range pools {
		resp.Pools = append(resp.Pools, *p)
	}
	sort.Slice(resp.Pools, func(i, j int) bool { return resp.Pools[i].Name < resp.Pools[j].Name })
	s.writeJSON(w, http.StatusOK, resp)
}

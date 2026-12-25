package server

import (
	"context"
	"sync"
	"time"

	"github.com/gm2211/grove/internal/dispatch"
	"github.com/gm2211/grove/internal/nomad"
)

const (
	// jobsRunningTTL is how long one look at the jobs answers every worker's poll.
	jobsRunningTTL     = 10 * time.Second
	jobsRunningTimeout = 5 * time.Second
	// jobsRunningStale is how old the previous look may be and still answer a poll that arrives
	// while another request is taking a new one.
	jobsRunningStale = time.Minute
)

// jobsRunning is the last look at which Macs run jobs.
type jobsRunning struct {
	mu sync.Mutex // held by the one request taking a look

	data sync.Mutex // guards the fields below
	at   time.Time
	look jobsLook
}

// jobsLook is one look. ok is false when the jobs or the VMs' allocations could not be read;
// unplaced means a placed job's Mac is unknown.
type jobsLook struct {
	ok       bool
	unplaced bool
	workers  map[string]bool // Macs a job of grove's queue is placed on
	vms      map[string]bool // VMs running any allocation (nomad.NodeLoads, as the fleet uses)
}

// jobsRunningOn says whether a job is running, or being set up, on worker: one grove placed there
// that hasn't ended (an image still being pulled included, and a sealed pool's job in one of its
// VMs), or any allocation running in one of its VMs. nil means unknown. The worker's broker waits
// for false before restarting anything on its own.
func (s *Server) jobsRunningOn(ctx context.Context, worker string) *bool {
	look := s.lookAtJobs(ctx)
	if !look.ok {
		return nil
	}
	busy := look.workers[worker]
	for _, vm := range s.fleetReconcile.WorkerVMsFor(worker) {
		busy = busy || look.vms[vm.Name]
	}
	if !busy && look.unplaced {
		return nil
	}
	return &busy
}

// lookAtJobs returns the current look, taking a new one when it is older than jobsRunningTTL. A
// poll never waits for another's look, since brokers fetch their entries on it: meanwhile it gets
// the previous one, if that is younger than jobsRunningStale.
func (s *Server) lookAtJobs(ctx context.Context) jobsLook {
	c := &s.jobsRunning
	current := func(maxAge time.Duration) (jobsLook, bool) {
		c.data.Lock()
		defer c.data.Unlock()
		if time.Since(c.at) < maxAge {
			return c.look, true
		}
		return jobsLook{}, false
	}
	if look, ok := current(jobsRunningTTL); ok {
		return look
	}
	if !c.mu.TryLock() {
		look, _ := current(jobsRunningStale)
		return look
	}
	defer c.mu.Unlock()
	if look, ok := current(jobsRunningTTL); ok {
		return look
	}
	ctx, cancel := context.WithTimeout(ctx, jobsRunningTimeout)
	defer cancel()
	look := s.readJobs(ctx)
	c.data.Lock()
	defer c.data.Unlock()
	c.at, c.look = time.Now(), look
	return look
}

func (s *Server) readJobs(ctx context.Context) jobsLook {
	jobs, err := s.dispatch.List(ctx)
	if err != nil {
		return jobsLook{}
	}
	look := jobsLook{ok: true, workers: map[string]bool{}}
	for _, j := range jobs {
		live := j.Status == dispatch.StatusPending || j.Status == dispatch.StatusRunning
		if !live || j.AllocID == "" {
			continue // over, or not placed on any Mac yet
		}
		if j.Placement == nil || j.Placement.WorkerID == "" {
			look.unplaced = true
			continue
		}
		look.workers[j.Placement.WorkerID] = true
	}
	if loads, ok := nomad.AsNodeLoads(s.nomad); ok {
		if look.vms, err = loads.VMLoads(ctx); err != nil {
			return jobsLook{}
		}
	}
	return look
}

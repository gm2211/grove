package server

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/gm2211/grove/internal/fleet"
	"github.com/gm2211/grove/internal/nomad"
)

const recycleDrainDeadline = 2 * time.Hour

// handleRecycleVM finds the Nomad node running vm (matched by meta.vm), drains it, and returns
// 202 immediately. A background goroutine deletes the VM via Orchard once the node has 0 running
// allocations, or once the drain deadline passes (whichever comes first). A sealed VM has no node:
// it is deleted right away, and its own shutdown script does the draining.
func (s *Server) handleRecycleVM(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if name == "" {
		http.Error(w, "vm name required", http.StatusBadRequest)
		return
	}

	ctx := r.Context()
	nodes, err := s.nomad.ListNodes(ctx)
	if err != nil {
		s.writeError(w, http.StatusBadGateway, err)
		return
	}
	var nodeID string
	found := false
	for _, n := range nodes {
		if n.Meta["vm"] == name {
			nodeID = n.ID
			found = true
			break
		}
	}
	if !found {
		// A sealed VM (network: isolated) runs no Nomad client to drain. Deleting it runs its
		// shutdown script instead, which stops new jobs landing in it and waits for the running
		// ones to finish (see internal/fleet's sealed shutdown script).
		if vm, verr := s.orchard.GetVM(ctx, name); verr == nil && vm != nil && fleet.IsolatedVM(*vm) {
			go s.deleteVM(name, fleet.VMRemoval{Reason: "recycle", Exception: fleet.ExceptSealed})
			s.writeJSON(w, http.StatusAccepted, map[string]any{"drainStarted": true})
			return
		}
		http.Error(w, fmt.Sprintf("no nomad node found for vm %q", name), http.StatusNotFound)
		return
	}

	if err := s.nomad.DrainNode(ctx, nodeID, true, recycleDrainDeadline); err != nil {
		s.writeError(w, http.StatusBadGateway, err)
		return
	}

	go s.finishRecycle(name, nodeID)

	s.writeJSON(w, http.StatusAccepted, map[string]any{"drainStarted": true})
}

func (s *Server) finishRecycle(vmName, nodeID string) {
	ctx, cancel := context.WithTimeout(context.Background(), recycleDrainDeadline)
	defer cancel()

	ticker := time.NewTicker(s.opts.RecyclePollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			s.log.Warn("recycle: drain deadline reached, deleting vm anyway", "vm", vmName, "node", nodeID)
			s.deleteVM(vmName, fleet.VMRemoval{Reason: "recycle: drain deadline reached", Exception: fleet.ExceptDrainDeadline})
			return
		case <-ticker.C:
			nodes, err := s.nomad.ListNodes(ctx)
			if err != nil {
				s.log.Warn("recycle: list nodes failed", "vm", vmName, "err", err)
				continue
			}
			for _, n := range nodes {
				if n.ID != nodeID {
					continue
				}
				if n.RunningAllocs == 0 {
					busy := fleet.BusyView{Known: true, Busy: map[string]bool{}}
					// Running is not the whole story: a job still being set up is pending (#331).
					if l, ok := nomad.AsNodeLoads(s.nomad); ok {
						if loads, err := l.VMLoads(ctx); err == nil {
							busy.Busy = loads
						}
					}
					if !busy.Idle(vmName) {
						break
					}
					s.deleteVM(vmName, fleet.VMRemoval{Reason: "recycle", Busy: busy})
					return
				}
				break
			}
		}
	}
}

func (s *Server) deleteVM(name string, v fleet.VMRemoval) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	v.Name = name
	if err := fleet.RemoveVM(ctx, fleet.Remover{Orchard: s.orchard, Allocs: fleet.NomadLiveAllocs(s.nomad), Log: s.log}, v); err != nil {
		s.log.Error("recycle: delete vm failed", "vm", name, "err", err)
	} else {
		s.log.Info("recycle: vm deleted", "vm", name)
	}
	if s.recycleDone != nil {
		s.recycleDone <- name
	}
}

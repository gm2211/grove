package nomad

import (
	"context"
	"errors"
	"fmt"
	"time"

	nomadapi "github.com/hashicorp/nomad/api"
)

// NodeSummary is the part of a Nomad node that one cheap list call returns: enough to find nodes
// that are gone without fetching every node and its allocations, as ListNodes does.
type NodeSummary struct {
	ID     string
	Name   string
	Status string // ready | down | initializing | disconnected
	// NodePool is the pool the node registered in. Under strict client introduction that is the
	// pool its introduction token was bound to, not something the node chose.
	NodePool string
	// Eligible is false for a node the scheduler places nothing on (drained, or marked so).
	Eligible bool
	// DrainReason, DrainStatus and DrainStartedAt describe the node's latest drain, when it has
	// had one: DrainReason is ReplaceDrain for one DrainNodeToReplace started, else "". DrainStatus
	// is "draining", "complete" or "canceled".
	DrainReason    string
	DrainStatus    string
	DrainStartedAt time.Time
}

// ReplaceDrain marks a drain grove started to replace the node's VM once its job is done. Nomad
// keeps it in the node's LastDrain until a new drain starts, which replaces it.
const ReplaceDrain = "replace-vm"

// drainReasonKey is the drain metadata key holding ReplaceDrain.
const drainReasonKey = "grove.drain"

// DrainNodeToReplace is DrainNode, marked as ReplaceDrain.
func (c *client) DrainNodeToReplace(ctx context.Context, nodeID string, deadline time.Duration) error {
	_, err := c.raw.Nodes().UpdateDrainOpts(nodeID, &nomadapi.DrainOptions{
		DrainSpec: &nomadapi.DrainSpec{Deadline: deadline},
		Meta:      map[string]string{drainReasonKey: ReplaceDrain},
	}, wOpts(ctx))
	return err
}

// NodePurger finds and removes Nomad client nodes. Every recycled or restarted VM boots a fresh
// Nomad client, which registers as a new node, and the old one stays behind as "down" until the
// server garbage-collects it. Purging needs node:write. The concrete Client returned by New
// implements it; see AsNodePurger.
type NodePurger interface {
	// ListNodeSummaries lists every node with one API call.
	ListNodeSummaries(ctx context.Context) ([]NodeSummary, error)
	// PurgeNode deregisters a node. A node that is in fact alive registers itself again on its
	// next heartbeat, so purging is never destructive. An already-gone node is not an error.
	PurgeNode(ctx context.Context, nodeID string) error
}

// AsNodePurger returns c's NodePurger implementation, if it has one.
func AsNodePurger(c Client) (NodePurger, bool) {
	p, ok := c.(NodePurger)
	return p, ok
}

func (c *client) ListNodeSummaries(ctx context.Context) ([]NodeSummary, error) {
	stubs, _, err := c.raw.Nodes().List(qOpts(ctx))
	if err != nil {
		return nil, fmt.Errorf("nomad: list nodes: %w", wrapDenied(err))
	}
	out := make([]NodeSummary, 0, len(stubs))
	for _, s := range stubs {
		if s == nil {
			continue
		}
		n := NodeSummary{ID: s.ID, Name: s.Name, Status: s.Status, NodePool: s.NodePool,
			Eligible: s.SchedulingEligibility == nomadapi.NodeSchedulingEligible}
		if d := s.LastDrain; d != nil {
			n.DrainReason, n.DrainStatus, n.DrainStartedAt = d.Meta[drainReasonKey], string(d.Status), d.StartedAt
		}
		out = append(out, n)
	}
	return out, nil
}

func (c *client) PurgeNode(ctx context.Context, nodeID string) error {
	if _, _, err := c.raw.Nodes().Purge(nodeID, qOpts(ctx)); err != nil {
		err = wrapNotFound(err)
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		return fmt.Errorf("nomad: purge node %s: %w", nodeID, wrapDenied(err))
	}
	return nil
}

// SandboxHostNodeName is the Nomad node name of the control plane's own client, the one that runs
// `grove sandbox run` for sealed pools (see internal/install). Its introduction token is bound to
// this name, and the roll call leaves it alone.
const SandboxHostNodeName = "grove-sandbox-host"

// NodePools creates Nomad node pools. Each shared fleet pool registers its VMs in a node pool of
// its own name (the introduction token binds a VM to it), and grove's jobs for that pool name it,
// so a node can only ever be handed its own pool's jobs. Needs node_pool:write (the management
// token). The concrete Client returned by New implements it; see AsNodePools.
type NodePools interface {
	// EnsureNodePool creates the pool if it doesn't exist. An existing pool is left as it is.
	EnsureNodePool(ctx context.Context, name, description string) error
}

// AsNodePools returns c's NodePools implementation, if it has one.
func AsNodePools(c Client) (NodePools, bool) {
	p, ok := c.(NodePools)
	return p, ok
}

func (c *client) EnsureNodePool(ctx context.Context, name, description string) error {
	if _, _, err := c.raw.NodePools().Info(name, qOpts(ctx)); err == nil {
		return nil
	} else if !errors.Is(wrapNotFound(err), ErrNotFound) {
		return fmt.Errorf("nomad: read node pool %s: %w", name, wrapDenied(err))
	}
	if _, err := c.raw.NodePools().Register(&nomadapi.NodePool{Name: name, Description: description}, wOpts(ctx)); err != nil {
		return fmt.Errorf("nomad: create node pool %s: %w", name, wrapDenied(err))
	}
	return nil
}

// NodeLoads reports which VMs' Nomad clients have joined and whether each runs a job, for the
// fleet autoscaler. The concrete Client returned by New implements it; see AsNodeLoads.
type NodeLoads interface {
	// VMLoads maps meta.vm of every ready node to whether it has a job: an allocation running, or
	// placed and still being set up (pending, unless Nomad has been told to stop it). A node
	// that is not ready (down, disconnected) but still holds a running, pending or unknown
	// allocation maps to true, so its VM is never taken for idle under a job it may still be
	// running. Other non-ready nodes, and nodes without meta.vm, are left out.
	VMLoads(ctx context.Context) (map[string]bool, error)
}

// RunningVMs says which VMs plainly run a job, for the prober, which leaves those without a test
// job: a job still being set up may never start, so it proves nothing. The concrete Client
// returned by New implements it; see AsRunningVMs.
type RunningVMs interface {
	// RunningVMs maps meta.vm of every ready node to whether it has a running allocation.
	RunningVMs(ctx context.Context) (map[string]bool, error)
}

// AsRunningVMs returns c's RunningVMs implementation, if it has one.
func AsRunningVMs(c Client) (RunningVMs, bool) {
	r, ok := c.(RunningVMs)
	return r, ok
}

// AsNodeLoads returns c's NodeLoads implementation, if it has one.
func AsNodeLoads(c Client) (NodeLoads, bool) {
	l, ok := c.(NodeLoads)
	return l, ok
}

func (c *client) VMLoads(ctx context.Context) (map[string]bool, error) {
	return c.eachVM(ctx, true, hasJob)
}

func (c *client) RunningVMs(ctx context.Context) (map[string]bool, error) {
	return c.eachVM(ctx, false, func(allocs []*nomadapi.Allocation) bool { return runningAllocCount(allocs) > 0 })
}

// eachVM maps meta.vm of every ready node to busy of its allocations. With lost, a node that is not
// ready but still holds a live allocation maps to true.
func (c *client) eachVM(ctx context.Context, lost bool, busy func([]*nomadapi.Allocation) bool) (map[string]bool, error) {
	stubs, _, err := c.raw.Nodes().List(qOpts(ctx))
	if err != nil {
		return nil, fmt.Errorf("nomad: list nodes: %w", wrapDenied(err))
	}
	out := map[string]bool{}
	for _, stub := range stubs {
		if stub == nil {
			continue
		}
		ready := stub.Status == "ready"
		// A non-ready node matters only while it still holds a live allocation, so list those
		// first and skip the node's Info when there are none.
		allocs, _, err := c.raw.Nodes().Allocations(stub.ID, qOpts(ctx))
		if err != nil {
			return nil, fmt.Errorf("nomad: list allocations for node %s: %w", stub.ID, err)
		}
		if !ready && !(lost && hasLiveAlloc(allocs)) {
			continue
		}
		node, _, err := c.raw.Nodes().Info(stub.ID, qOpts(ctx))
		if err != nil {
			return nil, fmt.Errorf("nomad: get node %s: %w", stub.ID, err)
		}
		vm := node.Meta["vm"]
		if vm == "" {
			continue
		}
		out[vm] = out[vm] || !ready || busy(allocs)
	}
	return out, nil
}

// hasJob reports whether a ready node has a job: an allocation running, or pending and still wanted
// (its image is being pulled or its task set up). A pending one Nomad has been told to stop or
// evict never started and never will.
func hasJob(allocs []*nomadapi.Allocation) bool {
	for _, a := range allocs {
		stopping := a.DesiredStatus == nomadapi.AllocDesiredStatusStop || a.DesiredStatus == nomadapi.AllocDesiredStatusEvict
		if a.ClientStatus == nomadapi.AllocClientStatusRunning || (a.ClientStatus == nomadapi.AllocClientStatusPending && !stopping) {
			return true
		}
	}
	return false
}

// hasLiveAlloc reports whether any allocation may still be running: running, pending, or unknown
// (its node lost contact while it ran).
func hasLiveAlloc(allocs []*nomadapi.Allocation) bool {
	for _, a := range allocs {
		switch a.ClientStatus {
		case nomadapi.AllocClientStatusRunning, nomadapi.AllocClientStatusPending, nomadapi.AllocClientStatusUnknown:
			return true
		}
	}
	return false
}

// LiveAllocs counts the allocations that hold a job (hasJob's test, one by one) on every node named
// vm, whatever its status: the fleet's tripwire asks it right before deleting a VM it took for idle
// (fleet.RemoveVM). The concrete Client returned by New implements it.
func (c *client) LiveAllocs(ctx context.Context, vm string) (int, error) {
	stubs, _, err := c.raw.Nodes().List(qOpts(ctx))
	if err != nil {
		return 0, fmt.Errorf("nomad: list nodes: %w", wrapDenied(err))
	}
	n := 0
	for _, stub := range stubs {
		if stub == nil || stub.Name != vm {
			continue
		}
		allocs, _, err := c.raw.Nodes().Allocations(stub.ID, qOpts(ctx))
		if err != nil {
			return 0, fmt.Errorf("nomad: list allocations for node %s: %w", stub.ID, err)
		}
		for _, a := range allocs {
			if hasJob([]*nomadapi.Allocation{a}) {
				n++
			}
		}
	}
	return n, nil
}

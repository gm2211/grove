// Package nomadprobe runs the control plane's test job: a fixed, one-line batch job pinned to one
// Nomad node, to prove that a VM of a worker Mac really runs a job. A worker asks for it (the
// Grove-Worker-Request header on its broker poll, spec S5: no new route) from `grove worker
// verify`, `grove setup` and `grove doctor --fix`; the control plane picks the node itself from
// Orchard's VM on that worker and never takes a name, an image or a command from the request.
//
// It does not go through dispatch.Service: no job record, no payload, no meta, never redispatched.
// The job is always purged.
package nomadprobe

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/gm2211/grove/internal/dispatch"
	"github.com/gm2211/grove/internal/fleet"
	"github.com/gm2211/grove/internal/nomad"
	"github.com/gm2211/grove/internal/orchard"
)

// Per-VM statuses.
const (
	StatusOK       = "ok"
	StatusFailed   = "failed"
	StatusNotReady = "not-ready"
	StatusTimeout  = "timeout"
)

// Defaults.
const (
	DefaultAllocTimeout = 2 * time.Minute
	// DefaultPullTimeout is how long an allocation its VM has accepted may take: the first job on a
	// new VM pulls the runner image, about 2 GB with Specify's tools in it (images/formal-tools).
	DefaultPullTimeout = 8 * time.Minute
	DefaultPoll        = 2 * time.Second
	// DefaultMinInterval is how often one worker may have a test run: one per 10 minutes. A run
	// that found something wrong may be repeated after FailedRetryAfter, since the repair it
	// leads to is what the second run is for.
	DefaultMinInterval = 10 * time.Minute
	FailedRetryAfter   = 30 * time.Second
	DefaultKeep        = time.Hour
	detailMax          = 200
	keepPerWorker      = 8
)

// VMResult is how the test job went on one VM.
type VMResult struct {
	VM     string `json:"vm"`
	Pool   string `json:"pool,omitempty"`
	Node   string `json:"node,omitempty"`
	Status string `json:"status"`
	Detail string `json:"detail,omitempty"`
}

// Result is the answer to one request id. Done is false while the run is still going. Refused
// says no test ran at all (Note says why): another run is going, one ran too recently, or this
// control plane cannot run one.
type Result struct {
	ID      string     `json:"id"`
	Done    bool       `json:"done"`
	VMs     []VMResult `json:"vms,omitempty"`
	Note    string     `json:"note,omitempty"`
	Refused bool       `json:"refused,omitempty"`
}

// Failed lists the VMs whose test did not pass.
func (r Result) Failed() []VMResult {
	var out []VMResult
	for _, v := range r.VMs {
		if v.Status != StatusOK {
			out = append(out, v)
		}
	}
	return out
}

// NodeLister lists Nomad nodes with their node pool (nomad.NodePurger has it).
type NodeLister interface {
	ListNodeSummaries(ctx context.Context) ([]nomad.NodeSummary, error)
}

// Prober runs test jobs. The zero value is not usable; set Nomad, Nodes, Pools and VMs.
type Prober struct {
	// Nomad is the management client: it registers and purges the probe job.
	Nomad nomad.Client
	Nodes NodeLister
	// Loads says which VMs already run a job (nomad.RunningVMs); optional. A VM that does is
	// reported ok without a test job: it is plainly running one.
	Loads nomad.RunningVMs
	// Pools is fleet.yaml's pools as dispatch renders them.
	Pools func() (map[string]dispatch.PoolConfig, error)
	// VMs lists the VMs Orchard has, through the cutoff gate.
	VMs func(ctx context.Context, worker string) ([]orchard.VM, error)

	AllocTimeout time.Duration // per VM, until it accepts the job (default 2m)
	PullTimeout  time.Duration // per VM, once it has: the image pull and the job (default 8m)
	Poll         time.Duration // default 2s
	MinInterval  time.Duration // between runs of one worker (default 10m)
	Keep         time.Duration // how long a result is kept (default 1h)
	Now          func() time.Time

	mu      sync.Mutex
	workers map[string]*workerState
}

type workerState struct {
	runs     []*run
	inflight bool
	last     time.Time // when the last run started
	lastBad  bool      // whether it found something wrong
	lastGood *run      // the last run that found nothing wrong, while kept
}

type run struct {
	res  Result
	at   time.Time
	done chan struct{}
}

func (p *Prober) now() time.Time {
	if p.Now != nil {
		return p.Now()
	}
	return time.Now()
}

func (p *Prober) allocTimeout() time.Duration {
	if p.AllocTimeout > 0 {
		return p.AllocTimeout
	}
	return DefaultAllocTimeout
}

func (p *Prober) pullTimeout() time.Duration {
	if p.PullTimeout > 0 {
		return p.PullTimeout
	}
	return max(DefaultPullTimeout, p.allocTimeout())
}

func (p *Prober) poll() time.Duration {
	if p.Poll > 0 {
		return p.Poll
	}
	return DefaultPoll
}

func (p *Prober) minInterval() time.Duration {
	if p.MinInterval > 0 {
		return p.MinInterval
	}
	return DefaultMinInterval
}

func (p *Prober) keep() time.Duration {
	if p.Keep > 0 {
		return p.Keep
	}
	return DefaultKeep
}

// Request is what the broker poll calls: the first request with id starts a run for worker in the
// background and answers Done=false; the same id later gets the progress or the final answer, and
// an answered id is never run again. A run already going for the worker, or one that started less
// than MinInterval ago, refuses a new id (and the refusal is final for that id).
func (p *Prober) Request(worker, id string) Result {
	r, start := p.begin(worker, id)
	if start {
		go p.execute(r, worker, id)
	}
	return p.snapshot(r)
}

// Run is Request that waits for the answer (or ctx).
func (p *Prober) Run(ctx context.Context, worker, id string) Result {
	r, start := p.begin(worker, id)
	if start {
		go p.execute(r, worker, id)
	}
	select {
	case <-r.done:
	case <-ctx.Done():
	}
	return p.snapshot(r)
}

func (p *Prober) snapshot(r *run) Result {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := r.res
	out.VMs = append([]VMResult(nil), r.res.VMs...)
	return out
}

func (p *Prober) begin(worker, id string) (*run, bool) {
	now := p.now()
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.workers == nil {
		p.workers = map[string]*workerState{}
	}
	for w, ws := range p.workers {
		kept := ws.runs[:0]
		for _, r := range ws.runs {
			if now.Sub(r.at) < p.keep() || !r.res.Done {
				kept = append(kept, r)
			}
		}
		ws.runs = kept
		if len(ws.runs) == 0 && !ws.inflight && now.Sub(ws.last) >= p.keep() {
			delete(p.workers, w)
		}
	}
	ws := p.workers[worker]
	if ws == nil {
		ws = &workerState{}
		p.workers[worker] = ws
	}
	for _, r := range ws.runs {
		if r.res.ID == id {
			return r, false
		}
	}
	r := &run{res: Result{ID: id}, at: now, done: make(chan struct{})}
	refuse := func(note string) {
		r.res.Done, r.res.Refused, r.res.Note = true, true, note
		close(r.done)
	}
	switch {
	case ws.inflight:
		refuse("a test job for this worker is already running")
	case !ws.last.IsZero() && now.Sub(ws.last) < p.minInterval() && !ws.lastBad && ws.lastGood != nil && ws.lastGood.res.Done:
		// A run passed moments ago: that is the answer, not a refusal (setup right after
		// verify must not read "no test ran" as a failure). Nothing new runs.
		r.res = ws.lastGood.res
		r.res.ID = id
		r.res.Note = "a test job passed on each VM " + now.Sub(ws.lastGood.at).Round(time.Second).String() + " ago; not run again so soon"
		close(r.done)
	case !ws.last.IsZero() && now.Sub(ws.last) < p.minInterval() && !(ws.lastBad && now.Sub(ws.last) >= FailedRetryAfter):
		refuse("a test job ran for this worker less than " + p.minInterval().String() + " ago")
	default:
		ws.inflight, ws.last = true, now
	}
	ws.runs = append(ws.runs, r)
	if len(ws.runs) > keepPerWorker {
		ws.runs = ws.runs[len(ws.runs)-keepPerWorker:]
	}
	return r, !r.res.Done
}

func (p *Prober) execute(r *run, worker, id string) {
	slog.Info("nomad probe: running a test job on each VM of a worker", "worker", worker)
	// Bounded: every VM's wait is at most PullTimeout and they run side by side.
	ctx, cancel := context.WithTimeout(context.Background(), p.pullTimeout()+2*p.allocTimeout()+time.Minute)
	defer cancel()
	vms, note := p.runAll(ctx, worker, id)
	bad := len(note) > 0 && len(vms) == 0
	for _, v := range vms {
		if v.Status != StatusOK {
			bad = true
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	r.res.VMs, r.res.Note, r.res.Done = vms, note, true
	if ws := p.workers[worker]; ws != nil {
		ws.inflight, ws.lastBad = false, bad
		if bad {
			ws.lastGood = nil
		} else {
			ws.lastGood = r
		}
	}
	close(r.done)
}

// Notes and details that say who is at fault, for Watch.
const (
	noteNoVM     = "no running VM of this worker is in a pool that takes test jobs"
	noteUntested = "this worker's running VMs are all in pools that take no test jobs"
	noteNoNodes  = "cannot list Nomad's nodes: "
)

type target struct {
	vm   orchard.VM
	pool string
	pc   dispatch.PoolConfig
}

func (p *Prober) runAll(ctx context.Context, worker, id string) ([]VMResult, string) {
	if p.Nomad == nil || p.Nodes == nil || p.Pools == nil || p.VMs == nil {
		return nil, "this control plane cannot run test jobs"
	}
	pools, err := p.Pools()
	if err != nil {
		return nil, "cannot read the fleet spec: " + capDetail(err.Error())
	}
	vms, err := p.VMs(ctx, worker)
	if err != nil {
		return nil, "cannot list this worker's VMs: " + capDetail(err.Error())
	}
	var targets []target
	untested := false
	for _, vm := range vms {
		pool, host := fleet.PoolAndHost(vm)
		w := vm.Worker
		if w == "" {
			w = host
		}
		if w != worker || vm.Status != "running" {
			continue
		}
		pc, ok := pools[pool]
		if !ok || pc.Isolated || pc.GPU != "" || pc.NoBroker {
			untested = true
			continue
		}
		targets = append(targets, target{vm: vm, pool: pool, pc: pc})
	}
	if len(targets) == 0 {
		if untested {
			return nil, noteUntested
		}
		return nil, noteNoVM
	}
	sort.Slice(targets, func(i, j int) bool { return targets[i].vm.Name < targets[j].vm.Name })

	nodes, err := p.Nodes.ListNodeSummaries(ctx)
	if err != nil {
		note := noteNoNodes + capDetail(err.Error())
		out := make([]VMResult, len(targets))
		for i, t := range targets {
			out[i] = VMResult{VM: t.vm.Name, Pool: t.pool, Status: StatusFailed, Detail: note}
		}
		return out, ""
	}
	var loads map[string]bool
	if p.Loads != nil {
		loads, _ = p.Loads.RunningVMs(ctx)
	}
	out := make([]VMResult, len(targets))
	var wg sync.WaitGroup
	for i, t := range targets {
		wg.Add(1)
		go func() {
			defer wg.Done()
			out[i] = p.probeVM(ctx, t, id, nodes, loads)
		}()
	}
	wg.Wait()
	return out, ""
}

// findNode is t's ready, eligible Nomad node: named like the VM, in its pool's node pool.
func findNode(t target, nodes []nomad.NodeSummary) (nomad.NodeSummary, string) {
	var found []nomad.NodeSummary
	for _, n := range nodes {
		if n.Name != t.vm.Name {
			continue
		}
		inPool := n.NodePool == t.pc.NodePool || (t.pc.NodePool == "" && (n.NodePool == "" || n.NodePool == "default"))
		if inPool && n.Status == "ready" && n.Eligible {
			found = append(found, n)
		}
	}
	switch len(found) {
	case 0:
		where := t.pc.NodePool
		if where == "" {
			where = "the default node pool"
		}
		return nomad.NodeSummary{}, "no ready, eligible Nomad node named " + t.vm.Name + " in " + where
	case 1:
		return found[0], ""
	}
	return nomad.NodeSummary{}, "more than one ready Nomad node is named " + t.vm.Name
}

func (p *Prober) probeVM(ctx context.Context, t target, id string, nodes []nomad.NodeSummary, loads map[string]bool) VMResult {
	res := VMResult{VM: t.vm.Name, Pool: t.pool}
	node, why := findNode(t, nodes)
	if why != "" {
		res.Status, res.Detail = StatusNotReady, why
		return res
	}
	res.Node = node.ID
	if loads[t.vm.Name] {
		res.Status, res.Detail = StatusOK, "running a job"
		return res
	}
	data := JobData{VM: t.vm.Name, ID: id, Pool: t.pool, NodePool: t.pc.NodePool, NodeID: node.ID, RunnerImage: t.pc.RunnerImage,
		MacOS: t.pc.OS == "darwin" || t.pool == "macos", Xcode: t.pc.Xcode}
	hcl, err := Render(data)
	if err != nil {
		res.Status, res.Detail = StatusFailed, capDetail(err.Error())
		return res
	}
	jobID := data.JobID()
	// Purged however this ends, even when the registration only half worked or ctx is gone.
	defer func() {
		pctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		_ = p.Nomad.StopJob(pctx, jobID, true)
	}()
	if err := p.Nomad.RegisterJobFile(ctx, hcl); err != nil {
		res.Status, res.Detail = StatusFailed, "registering the test job: "+capDetail(err.Error())
		return res
	}
	res.Status, res.Detail = p.wait(ctx, jobID, node.ID)
	return res
}

// wait polls the job's allocations until one ends, AllocTimeout passes with none, or PullTimeout
// passes with one that hasn't ended.
func (p *Prober) wait(ctx context.Context, jobID, nodeID string) (status, detail string) {
	start, patience := p.now(), p.allocTimeout()
	var last string
	for {
		allocs, err := p.Nomad.ListAllocations(ctx, jobID)
		if err != nil && !errors.Is(err, nomad.ErrNotFound) {
			last = "listing allocations: " + err.Error()
		}
		for _, a := range allocs {
			if a.NodeID != "" && a.NodeID != nodeID {
				return StatusFailed, "the test job was placed on another node than the one asked for"
			}
			switch a.ClientStatus {
			case "complete":
				return StatusOK, "ran a test job"
			case "failed", "lost":
				why := a.FailureReason
				if why == "" && a.ExitCode != nil {
					why = fmt.Sprintf("exit code %d", *a.ExitCode)
				}
				if why == "" {
					why = "the allocation ended " + a.ClientStatus
				}
				return StatusFailed, capDetail(why)
			default:
				last = "the allocation is " + a.ClientStatus
				patience = p.pullTimeout()
			}
		}
		if len(allocs) == 0 {
			last = p.evalDetail(ctx, jobID)
		}
		if p.now().Sub(start) >= patience {
			if last == "" {
				last = "no allocation yet"
			}
			return StatusTimeout, capDetail("no result in " + patience.String() + ": " + last)
		}
		select {
		case <-ctx.Done():
			return StatusTimeout, "the control plane stopped waiting"
		case <-time.After(p.poll()):
		}
	}
}

func (p *Prober) evalDetail(ctx context.Context, jobID string) string {
	evals, err := p.Nomad.JobEvaluations(ctx, jobID)
	if err != nil || len(evals) == 0 {
		return ""
	}
	e := evals[0]
	parts := []string{"evaluation " + e.Status}
	if e.StatusDescription != "" {
		parts = append(parts, e.StatusDescription)
	}
	for _, m := range e.FailedTGAllocs {
		for c, n := range m.ConstraintFiltered {
			parts = append(parts, fmt.Sprintf("%s filtered %d node(s)", c, n))
		}
		for d, n := range m.DimensionExhausted {
			parts = append(parts, fmt.Sprintf("%s exhausted on %d node(s)", d, n))
		}
	}
	sort.Strings(parts[1:])
	return strings.Join(parts, "; ")
}

// capDetail keeps the printable ASCII of s, at most 200 bytes: Nomad's and Orchard's text is
// shown on another machine's terminal.
func capDetail(s string) string {
	var b strings.Builder
	for _, r := range s {
		if b.Len() >= detailMax {
			break
		}
		if r < 0x20 || r > 0x7e {
			r = ' '
		}
		b.WriteRune(r)
	}
	return strings.TrimSpace(b.String())
}

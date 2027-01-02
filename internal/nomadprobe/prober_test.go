package nomadprobe

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gm2211/grove/internal/compute"
	"github.com/gm2211/grove/internal/dispatch"
	"github.com/gm2211/grove/internal/nomad"
	"github.com/gm2211/grove/internal/orchard"
)

const (
	id1 = "0123456789abcdef0123456789abcdef"
	id2 = "fedcba9876543210fedcba9876543210"
	id3 = "00112233445566778899aabbccddeeff"
	n1  = "11111111-2222-4333-8444-555555555555"
	n2  = "66666666-7777-4888-9999-aaaaaaaaaaaa"
)

// fakeNomad is a nomad.Client that records what a probe registers, runs and purges.
type fakeNomad struct {
	nomad.Client // every method the prober does not use panics

	mu        sync.Mutex
	registers []string
	stops     []string // "<id> purge=<bool>"
	regErr    error
	// allocs is what ListAllocations answers for a job (by node id found in its HCL).
	allocFor func(hcl string) []nomad.Allocation
	evals    []nomad.Evaluation
	jobs     map[string]string
}

func (f *fakeNomad) RegisterJobFile(_ context.Context, hcl string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.registers = append(f.registers, hcl)
	if f.regErr != nil {
		return f.regErr
	}
	if f.jobs == nil {
		f.jobs = map[string]string{}
	}
	start := strings.Index(hcl, `job "`) + len(`job "`)
	f.jobs[hcl[start:start+strings.Index(hcl[start:], `"`)]] = hcl
	return nil
}

func (f *fakeNomad) ListAllocations(_ context.Context, jobID string) ([]nomad.Allocation, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	hcl, ok := f.jobs[jobID]
	if !ok {
		return nil, nomad.ErrNotFound
	}
	if f.allocFor == nil {
		return nil, nil
	}
	return f.allocFor(hcl), nil
}

func (f *fakeNomad) JobEvaluations(context.Context, string) ([]nomad.Evaluation, error) {
	return f.evals, nil
}

func (f *fakeNomad) StopJob(_ context.Context, id string, purge bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stops = append(f.stops, fmt.Sprintf("%s purge=%v", id, purge))
	delete(f.jobs, id)
	return nil
}

type fakeNodes struct{ nodes []nomad.NodeSummary }

func (f fakeNodes) ListNodeSummaries(context.Context) ([]nomad.NodeSummary, error) {
	return f.nodes, nil
}

type fakeLoads map[string]bool

func (f fakeLoads) RunningVMs(context.Context) (map[string]bool, error) { return f, nil }

type clock struct {
	mu   sync.Mutex
	t    time.Time
	step time.Duration
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(c.step)
	return c.t
}

func (c *clock) advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func vm(name, worker, status string) orchard.VM {
	return orchard.VM{Name: name, Worker: worker, Status: status}
}

func complete(string) []nomad.Allocation {
	return []nomad.Allocation{{ClientStatus: "complete"}}
}

type harness struct {
	p     *Prober
	nomad *fakeNomad
	clk   *clock
	vms   []orchard.VM
	nodes []nomad.NodeSummary
}

func newHarness() *harness {
	h := &harness{
		nomad: &fakeNomad{allocFor: complete},
		clk:   &clock{t: time.Date(2026, 12, 13, 9, 0, 0, 0, time.UTC)},
		vms: []orchard.VM{
			vm("linux-mac1-1", "mac1", "running"),
			vm("linux-mac2-1", "mac2", "running"),
		},
		nodes: []nomad.NodeSummary{
			{ID: n1, Name: "linux-mac1-1", Status: "ready", NodePool: "linux", Eligible: true},
			{ID: n2, Name: "linux-mac2-1", Status: "ready", NodePool: "linux", Eligible: true},
		},
	}
	h.p = &Prober{
		Nomad: h.nomad,
		Nodes: nodesFunc(func() []nomad.NodeSummary { return h.nodes }),
		Pools: func() (map[string]dispatch.PoolConfig, error) {
			return map[string]dispatch.PoolConfig{
				"linux":  {Name: "linux", NodePool: "linux", RunnerImage: "ghcr.io/example/runner@sha256:abc"},
				"sealed": {Name: "sealed", Isolated: true},
				"gpu":    {Name: "gpu", NodePool: "gpu", GPU: compute.BackendCUDA, NoBroker: true},
				"macos":  {Name: "macos", NodePool: "macos", OS: "darwin", Xcode: true},
			}, nil
		},
		VMs:          func(context.Context, string) ([]orchard.VM, error) { return h.vms, nil },
		AllocTimeout: 2 * time.Minute,
		Poll:         time.Millisecond,
		Now:          h.clk.Now,
	}
	return h
}

type nodesFunc func() []nomad.NodeSummary

func (f nodesFunc) ListNodeSummaries(context.Context) ([]nomad.NodeSummary, error) { return f(), nil }

func TestRun_OneVMPassesAndTheJobIsPurged(t *testing.T) {
	h := newHarness()
	res := h.p.Run(context.Background(), "mac1", id1)
	if !res.Done || len(res.VMs) != 1 || res.VMs[0].Status != StatusOK || res.VMs[0].VM != "linux-mac1-1" || res.VMs[0].Node != n1 {
		t.Fatalf("result = %+v", res)
	}
	if len(h.nomad.registers) != 1 {
		t.Fatalf("registers = %d", len(h.nomad.registers))
	}
	hcl := h.nomad.registers[0]
	if !strings.Contains(hcl, `job "grove-probe-linux-mac1-1-01234567"`) || !strings.Contains(hcl, n1) || strings.Contains(hcl, n2) {
		t.Errorf("job:\n%s", hcl)
	}
	if got := h.nomad.stops; len(got) != 1 || got[0] != "grove-probe-linux-mac1-1-01234567 purge=true" {
		t.Errorf("stops = %v, want the job purged", got)
	}
}

func TestRun_NeverTouchesAnotherWorkersVMsOrSealedGPUOrStoppedOnes(t *testing.T) {
	h := newHarness()
	h.vms = append(h.vms,
		vm("sealed-mac1-1", "mac1", "running"),
		vm("gpu-mac1-1", "mac1", "running"),
		vm("linux-mac1-2", "mac1", "pending"),
		vm("nopool-mac1-1", "mac1", "running"),
	)
	h.nodes = append(h.nodes, nomad.NodeSummary{ID: n2, Name: "sealed-mac1-1", Status: "ready", NodePool: "sealed", Eligible: true})
	res := h.p.Run(context.Background(), "mac1", id1)
	if len(res.VMs) != 1 || res.VMs[0].VM != "linux-mac1-1" {
		t.Fatalf("probed %+v, want only linux-mac1-1", res.VMs)
	}
	for _, hcl := range h.nomad.registers {
		if strings.Contains(hcl, "mac2") || strings.Contains(hcl, "sealed") || strings.Contains(hcl, "gpu") {
			t.Errorf("another VM was probed:\n%s", hcl)
		}
	}
	// A worker with no such VM gets a note, not a run.
	h2 := newHarness()
	h2.vms = nil
	res = h2.p.Run(context.Background(), "mac1", id1)
	if !res.Done || len(res.VMs) != 0 || res.Note == "" || res.Refused {
		t.Fatalf("no VMs: %+v", res)
	}
}

func TestRun_NotReadyNodes(t *testing.T) {
	cases := map[string]func(*harness){
		"no node":    func(h *harness) { h.nodes = nil },
		"down":       func(h *harness) { h.nodes[0].Status = "down" },
		"ineligible": func(h *harness) { h.nodes[0].Eligible = false },
		"other pool": func(h *harness) { h.nodes[0].NodePool = "macos" },
		"two with a name": func(h *harness) {
			h.nodes = append(h.nodes, nomad.NodeSummary{ID: n2, Name: "linux-mac1-1", Status: "ready", NodePool: "linux", Eligible: true})
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			h := newHarness()
			mutate(h)
			res := h.p.Run(context.Background(), "mac1", id1)
			if len(res.VMs) != 1 || res.VMs[0].Status != StatusNotReady || res.VMs[0].Detail == "" {
				t.Fatalf("result = %+v", res)
			}
			if len(h.nomad.registers) != 0 {
				t.Error("a job was registered for a node that is not ready")
			}
		})
	}
}

func TestRun_BusyNodeIsOKWithoutAProbe(t *testing.T) {
	h := newHarness()
	h.p.Loads = fakeLoads{"linux-mac1-1": true}
	res := h.p.Run(context.Background(), "mac1", id1)
	if len(res.VMs) != 1 || res.VMs[0].Status != StatusOK || res.VMs[0].Detail != "running a job" {
		t.Fatalf("result = %+v", res)
	}
	if len(h.nomad.registers) != 0 || len(h.nomad.stops) != 0 {
		t.Errorf("a busy VM got a probe: %v %v", h.nomad.registers, h.nomad.stops)
	}
}

func TestRun_FailureAndTimeoutAreCappedAndPurged(t *testing.T) {
	h := newHarness()
	long := strings.Repeat("x", 500) + "\x1b[31mé"
	h.nomad.allocFor = func(string) []nomad.Allocation {
		return []nomad.Allocation{{ClientStatus: "failed", FailureReason: long}}
	}
	res := h.p.Run(context.Background(), "mac1", id1)
	v := res.VMs[0]
	if v.Status != StatusFailed || len(v.Detail) > 200 || strings.ContainsAny(v.Detail, "\x1bé") {
		t.Fatalf("failed result = %+v (len %d)", v, len(v.Detail))
	}
	if len(h.nomad.stops) != 1 || !strings.HasSuffix(h.nomad.stops[0], "purge=true") {
		t.Errorf("stops = %v", h.nomad.stops)
	}

	// An allocation that never ends: timeout, with the evaluation's reason.
	h2 := newHarness()
	h2.clk.step = 30 * time.Second
	h2.nomad.allocFor = nil
	h2.nomad.evals = []nomad.Evaluation{{Status: "blocked", StatusDescription: "created to place remaining allocations",
		FailedTGAllocs: map[string]nomad.AllocationMetric{"probe": {ConstraintFiltered: map[string]int{"${node.unique.id} = x": 1}}}}}
	res = h2.p.Run(context.Background(), "mac1", id1)
	v = res.VMs[0]
	if v.Status != StatusTimeout || !strings.Contains(v.Detail, "blocked") || len(v.Detail) > 200 {
		t.Fatalf("timeout result = %+v", v)
	}
	if len(h2.nomad.stops) != 1 {
		t.Errorf("stops = %v", h2.nomad.stops)
	}
}

func TestRun_ExitCodeIsTheDetailWhenNothingElseIs(t *testing.T) {
	h := newHarness()
	code := 3
	h.nomad.allocFor = func(string) []nomad.Allocation {
		return []nomad.Allocation{{ClientStatus: "failed", ExitCode: &code}}
	}
	if v := h.p.Run(context.Background(), "mac1", id1).VMs[0]; v.Status != StatusFailed || v.Detail != "exit code 3" {
		t.Fatalf("result = %+v", v)
	}
}

func TestRun_RegisterErrorStillPurges(t *testing.T) {
	h := newHarness()
	h.nomad.regErr = errors.New("register job: 500 \n boom")
	v := h.p.Run(context.Background(), "mac1", id1).VMs[0]
	if v.Status != StatusFailed || strings.Contains(v.Detail, "\n") {
		t.Fatalf("result = %+v", v)
	}
	if len(h.nomad.stops) != 1 || !strings.HasSuffix(h.nomad.stops[0], "purge=true") {
		t.Errorf("stops = %v, want a purge even though registering failed", h.nomad.stops)
	}
}

func TestRun_AnotherNodeIsAFailure(t *testing.T) {
	h := newHarness()
	h.nomad.allocFor = func(string) []nomad.Allocation {
		return []nomad.Allocation{{ClientStatus: "complete", NodeID: n2}}
	}
	if v := h.p.Run(context.Background(), "mac1", id1).VMs[0]; v.Status != StatusFailed {
		t.Fatalf("result = %+v", v)
	}
}

func TestRequest_DedupesRateLimitsAndOneRunPerWorker(t *testing.T) {
	h := newHarness()
	res := h.p.Run(context.Background(), "mac1", id1)
	if !res.Done || res.VMs[0].Status != StatusOK {
		t.Fatalf("first = %+v", res)
	}
	// The same id is the stored answer and never reruns, however much time passes.
	h.clk.advance(3 * time.Hour / 2 * 0)
	if again := h.p.Request("mac1", id1); !again.Done || len(again.VMs) != 1 || len(h.nomad.registers) != 1 {
		t.Fatalf("repeat = %+v, registers = %d", again, len(h.nomad.registers))
	}
	// A new id inside the interval, after a run that passed, gets that pass back (its own id,
	// a note saying how old it is) and runs nothing.
	h.clk.advance(time.Minute)
	second := h.p.Request("mac1", id2)
	if !second.Done || second.Refused || second.ID != id2 || len(second.VMs) != 1 || second.VMs[0].Status != StatusOK || !strings.Contains(second.Note, "passed") || len(h.nomad.registers) != 1 {
		t.Fatalf("second = %+v", second)
	}
	h.clk.advance(DefaultMinInterval)
	if still := h.p.Request("mac1", id2); still.Refused || still.ID != id2 || len(h.nomad.registers) != 1 {
		t.Fatalf("an answer must stay final for its id: %+v", still)
	}
	// Another worker is its own budget.
	if other := h.p.Run(context.Background(), "mac2", id3); other.Refused || len(other.VMs) != 1 || other.VMs[0].VM != "linux-mac2-1" {
		t.Fatalf("other worker = %+v", other)
	}
	// After the interval a new id runs.
	h.clk.advance(DefaultMinInterval)
	if later := h.p.Run(context.Background(), "mac1", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"); later.Refused || len(later.VMs) != 1 {
		t.Fatalf("later = %+v", later)
	}
}

func TestRequest_FailedRunMayBeRepeatedSoonerAfterARepair(t *testing.T) {
	h := newHarness()
	h.nomad.allocFor = func(string) []nomad.Allocation {
		return []nomad.Allocation{{ClientStatus: "failed", FailureReason: "no"}}
	}
	h.p.Run(context.Background(), "mac1", id1)
	if r := h.p.Request("mac1", id2); !r.Refused {
		t.Fatalf("an immediate repeat should be refused: %+v", r)
	}
	h.clk.advance(FailedRetryAfter)
	h.nomad.allocFor = complete
	if r := h.p.Run(context.Background(), "mac1", id3); r.Refused || r.VMs[0].Status != StatusOK {
		t.Fatalf("retry after a failure = %+v", r)
	}
}

func TestRequest_OneRunInFlightPerWorker(t *testing.T) {
	h := newHarness()
	release := make(chan struct{})
	h.nomad.allocFor = func(string) []nomad.Allocation {
		<-release
		return []nomad.Allocation{{ClientStatus: "complete"}}
	}
	first := h.p.Request("mac1", id1)
	if first.Done {
		t.Fatalf("a run that has just started is done: %+v", first)
	}
	if second := h.p.Request("mac1", id2); !second.Done || !second.Refused {
		t.Fatalf("a second id while one runs = %+v", second)
	}
	if poll := h.p.Request("mac1", id1); poll.Done {
		t.Fatalf("polling the running id = %+v", poll)
	}
	close(release)
	final := h.p.Run(context.Background(), "mac1", id1)
	if !final.Done || final.VMs[0].Status != StatusOK {
		t.Fatalf("final = %+v", final)
	}
}

func TestRequest_ResultsAreForgottenAfterAnHour(t *testing.T) {
	h := newHarness()
	h.p.Run(context.Background(), "mac1", id1)
	h.clk.advance(2 * time.Hour)
	h.p.Run(context.Background(), "mac2", id2) // any call sweeps
	h.p.mu.Lock()
	ws := h.p.workers["mac1"]
	h.p.mu.Unlock()
	if ws != nil && len(ws.runs) != 0 {
		t.Fatalf("kept %d old results", len(ws.runs))
	}
}

func TestRun_UnusableProberAnswersWithANote(t *testing.T) {
	res := (&Prober{}).Run(context.Background(), "mac1", id1)
	if !res.Done || res.Note == "" || len(res.VMs) != 0 {
		t.Fatalf("result = %+v", res)
	}
}

func TestRender_RefusesAnythingNotValidated(t *testing.T) {
	ok := JobData{VM: "linux-mac1-1", ID: id1, Pool: "linux", NodePool: "linux", NodeID: n1, RunnerImage: "ghcr.io/example/runner@sha256:abc"}
	if _, err := Render(ok); err != nil {
		t.Fatal(err)
	}
	bad := map[string]func(*JobData){
		"node id with a quote": func(d *JobData) { d.NodeID = n1 + `"` },
		"node id not a uuid":   func(d *JobData) { d.NodeID = "linux-mac1-1" },
		"node id uppercase":    func(d *JobData) { d.NodeID = "AAAAAAAA-2222-4333-8444-555555555555" },
		"empty node id":        func(d *JobData) { d.NodeID = "" },
		"pool injection":       func(d *JobData) { d.Pool = `linux"}` },
		"node pool injection":  func(d *JobData) { d.NodePool = "x\"\n  constraint {" },
		"vm name injection":    func(d *JobData) { d.VM = "a\"b" },
		"vm name slash":        func(d *JobData) { d.VM = "../x" },
		"short request id":     func(d *JobData) { d.ID = "abc" },
		"image with a space":   func(d *JobData) { d.RunnerImage = "img x" },
		"image with a newline": func(d *JobData) { d.RunnerImage = "img\nx" },
	}
	for name, mutate := range bad {
		d := ok
		mutate(&d)
		if hcl, err := Render(d); err == nil {
			t.Errorf("%s: rendered\n%s", name, hcl)
		}
	}
	// A macOS pool needs no image, and its Xcode variant runs xcodebuild.
	hcl, err := Render(JobData{VM: "macos-mac1-1", ID: id1, Pool: "macos", NodePool: "macos", NodeID: n1, MacOS: true, Xcode: true})
	if err != nil || !strings.Contains(hcl, "/usr/bin/xcodebuild") || !strings.Contains(hcl, `user   = "_grovejob"`) {
		t.Fatalf("macos: %v\n%s", err, hcl)
	}
	// An empty runner image is the default image; the constraint is the one node.
	hcl, err = Render(JobData{VM: "linux-mac1-1", ID: id1, Pool: "linux", NodeID: n1})
	if err != nil || !strings.Contains(hcl, dispatch.DefaultRunnerImage) || strings.Count(hcl, "constraint {") != 1 {
		t.Fatalf("default image: %v\n%s", err, hcl)
	}
}

func TestRun_MacOSPoolProbesWithTheXcodeVariant(t *testing.T) {
	h := newHarness()
	h.vms = []orchard.VM{vm("macos-mac1-1", "mac1", "running")}
	h.nodes = []nomad.NodeSummary{{ID: n1, Name: "macos-mac1-1", Status: "ready", NodePool: "macos", Eligible: true}}
	res := h.p.Run(context.Background(), "mac1", id1)
	if res.VMs[0].Status != StatusOK || len(h.nomad.registers) != 1 || !strings.Contains(h.nomad.registers[0], "/usr/bin/xcodebuild") {
		t.Fatalf("result = %+v\n%v", res, h.nomad.registers)
	}
}

// The first job on a new VM pulls the runner image, which takes minutes: an allocation the VM has
// accepted gets PullTimeout, and only a job no VM accepted is given up on after AllocTimeout.
func TestRun_AnAcceptedJobGetsTimeToPullItsImage(t *testing.T) {
	h := newHarness()
	h.clk.step = 20 * time.Second
	start := h.clk.t
	h.nomad.allocFor = func(string) []nomad.Allocation {
		if h.clk.Now().Sub(start) < 5*time.Minute {
			return []nomad.Allocation{{ClientStatus: "pending"}}
		}
		return complete("")
	}
	res := h.p.Run(context.Background(), "mac1", id1)
	if len(res.VMs) != 1 || res.VMs[0].Status != StatusOK {
		t.Fatalf("result = %+v, want ok after a five minute pull", res)
	}

	h = newHarness()
	h.clk.step = 20 * time.Second
	h.nomad.allocFor = func(string) []nomad.Allocation { return []nomad.Allocation{{ClientStatus: "pending"}} }
	res = h.p.Run(context.Background(), "mac1", id1)
	if len(res.VMs) != 1 || res.VMs[0].Status != StatusTimeout || !strings.Contains(res.VMs[0].Detail, "no result in 8m0s") {
		t.Fatalf("result = %+v, want a timeout after 8m", res)
	}
}

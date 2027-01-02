package nomad

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	nomadapi "github.com/hashicorp/nomad/api"
)

func TestNodeFromAPI_MapsResourcesAndAllocs(t *testing.T) {
	n := &nomadapi.Node{
		ID:                    "node-1",
		Name:                  "mac1",
		Status:                "ready",
		SchedulingEligibility: "eligible",
		Drain:                 false,
		NodeClass:             "linux",
		Datacenter:            "dc1",
		Attributes:            map[string]string{"os.name": "linux"},
		Meta:                  map[string]string{"pool": "linux", "host": "mac1"},
		NodeResources: &nomadapi.NodeResources{
			Cpu:    nomadapi.NodeCpuResources{CpuShares: 3200},
			Memory: nomadapi.NodeMemoryResources{MemoryMB: 8192},
		},
	}

	out := nodeFromAPI(n, 3)

	if out.ID != "node-1" || out.Name != "mac1" || out.Status != "ready" {
		t.Fatalf("unexpected mapping: %+v", out)
	}

	if out.CPUMHz != 3200 || out.MemoryMiB != 8192 {
		t.Errorf("want cpuMHz/memoryMiB 3200/8192, got %d/%d", out.CPUMHz, out.MemoryMiB)
	}

	if out.RunningAllocs != 3 {
		t.Errorf("want 3 running allocs, got %d", out.RunningAllocs)
	}

	if out.Meta["pool"] != "linux" || out.Meta["host"] != "mac1" {
		t.Errorf("want meta pool/host preserved, got %+v", out.Meta)
	}
}

func TestNodeFromAPI_NilNodeResources(t *testing.T) {
	out := nodeFromAPI(&nomadapi.Node{ID: "node-1"}, 0)

	if out.CPUMHz != 0 || out.MemoryMiB != 0 {
		t.Errorf("want zero cpu/memory when NodeResources is nil, got %d/%d", out.CPUMHz, out.MemoryMiB)
	}
}

func TestRunningAllocCount(t *testing.T) {
	allocs := []*nomadapi.Allocation{
		{ClientStatus: nomadapi.AllocClientStatusRunning},
		{ClientStatus: nomadapi.AllocClientStatusRunning},
		{ClientStatus: nomadapi.AllocClientStatusComplete},
		{ClientStatus: nomadapi.AllocClientStatusFailed},
	}

	if got := runningAllocCount(allocs); got != 2 {
		t.Errorf("want 2 running allocs, got %d", got)
	}
}

func TestPing_ContextCancelsStalledPeer(t *testing.T) {
	pathCh := make(chan string, 1)
	tokenCh := make(chan string, 1)
	doneCh := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		pathCh <- r.URL.Path
		tokenCh <- r.Header.Get("X-Nomad-Token")
		<-r.Context().Done()
		close(doneCh)
	}))
	defer server.Close()

	client, err := New(server.URL, "nomad-secret")
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Millisecond)
	defer cancel()
	if err := client.Ping(ctx); err == nil {
		t.Fatal("Ping() error = nil, want context deadline error")
	} else if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Ping() error = %v, want context deadline exceeded", err)
	}

	if got := <-pathCh; got != "/v1/status/leader" {
		t.Errorf("request path = %q, want /v1/status/leader", got)
	}
	if got := <-tokenCh; got != "nomad-secret" {
		t.Errorf("X-Nomad-Token = %q, want nomad-secret", got)
	}
	select {
	case <-doneCh:
	case <-time.After(time.Second):
		t.Fatal("stalled peer handler did not observe request cancellation")
	}
}

func TestPickTask_Deterministic(t *testing.T) {
	states := map[string]*nomadapi.TaskState{
		"zzz": {State: "running"},
		"aaa": {State: "dead"},
	}

	name, ts := pickTask(states)
	if name != "aaa" || ts.State != "dead" {
		t.Errorf("want the lowest-sorting task name (aaa), got %q", name)
	}
}

// A build/agent allocation also carries its "source" prestart task, which sorts first; the job's
// status, exit code and logs belong to "main".
func TestPickTask_PrefersMain(t *testing.T) {
	states := map[string]*nomadapi.TaskState{
		"source": {State: "dead"},
		"main":   {State: "running"},
	}

	name, ts := pickTask(states)
	if name != "main" || ts.State != "running" {
		t.Errorf("want the main task, got %q", name)
	}
}

func TestPickTask_Empty(t *testing.T) {
	name, ts := pickTask(nil)
	if name != "" || ts != nil {
		t.Errorf("want empty result for no task states, got (%q, %+v)", name, ts)
	}
}

func TestTerminalTaskDetails_ExitCode(t *testing.T) {
	ts := &nomadapi.TaskState{
		Events: []*nomadapi.TaskEvent{
			{Type: "Started"},
			{Type: "Terminated", ExitCode: 1},
			{Type: "Restarting"},
			{Type: "Terminated", ExitCode: 0},
		},
	}

	exitCode, signal, failureReason := terminalTaskDetails(ts)
	if exitCode == nil || *exitCode != 0 {
		t.Errorf("want the most recent Terminated exit code (0), got %v", exitCode)
	}
	if signal != nil {
		t.Errorf("want nil signal, got %v", *signal)
	}
	if failureReason != "" {
		t.Errorf("want empty failureReason, got %q", failureReason)
	}
}

func TestTerminalTaskDetails_NoTerminatedEvent(t *testing.T) {
	ts := &nomadapi.TaskState{Events: []*nomadapi.TaskEvent{{Type: "Started"}}}

	exitCode, signal, failureReason := terminalTaskDetails(ts)
	if exitCode != nil {
		t.Errorf("want nil exitCode when there's no Terminated event, got %v", *exitCode)
	}
	if signal != nil {
		t.Errorf("want nil signal, got %v", *signal)
	}
	if failureReason != "" {
		t.Errorf("want empty failureReason, got %q", failureReason)
	}
}

func TestTerminalTaskDetails_Nil(t *testing.T) {
	exitCode, signal, failureReason := terminalTaskDetails(nil)
	if exitCode != nil || signal != nil || failureReason != "" {
		t.Errorf("want all-zero for a nil TaskState, got (%v, %v, %q)", exitCode, signal, failureReason)
	}
}

func TestTerminalTaskDetails_Signal(t *testing.T) {
	ts := &nomadapi.TaskState{
		Events: []*nomadapi.TaskEvent{
			{Type: "Started"},
			{Type: "Terminated", ExitCode: 137, Signal: 9},
		},
	}

	exitCode, signal, _ := terminalTaskDetails(ts)
	if exitCode == nil || *exitCode != 137 {
		t.Errorf("want exit code 137, got %v", exitCode)
	}
	if signal == nil || *signal != 9 {
		t.Errorf("want signal 9, got %v", signal)
	}
}

func TestTerminalTaskDetails_InfraFault(t *testing.T) {
	cases := []struct {
		name string
		ev   nomadapi.TaskEvent
	}{
		{"driver error", nomadapi.TaskEvent{Type: "Driver Failure", DriverError: "failed to start task"}},
		{"setup error", nomadapi.TaskEvent{Type: "Setup Failure", SetupError: "failed to setup task"}},
		{"download error", nomadapi.TaskEvent{Type: "Failed Artifact Download", DownloadError: "failed to download artifact"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ts := &nomadapi.TaskState{Events: []*nomadapi.TaskEvent{&c.ev}}
			_, _, failureReason := terminalTaskDetails(ts)
			if failureReason == "" {
				t.Error("want a non-empty failureReason for an infra fault event")
			}
		})
	}
}

func TestFinishedAt(t *testing.T) {
	if got := finishedAt(&nomadapi.TaskState{}); got != nil {
		t.Errorf("want nil for a zero FinishedAt, got %v", got)
	}

	when := time.Now().Truncate(time.Second)

	got := finishedAt(&nomadapi.TaskState{FinishedAt: when})
	if got == nil || !got.Equal(when) {
		t.Errorf("want %v, got %v", when, got)
	}
}

func TestAllocFromStub(t *testing.T) {
	created := time.Now().Add(-time.Minute)

	stub := &nomadapi.AllocationListStub{
		ID:           "alloc-1",
		JobID:        "job-1",
		NodeID:       "node-1",
		NodeName:     "mac1",
		ClientStatus: "complete",
		CreateTime:   created.UnixNano(),
		TaskStates: map[string]*nomadapi.TaskState{
			"run": {
				Events: []*nomadapi.TaskEvent{{Type: "Terminated", ExitCode: 7}},
			},
		},
	}

	out := allocFromStub(stub)

	if out.ID != "alloc-1" || out.JobID != "job-1" || out.TaskName != "run" {
		t.Fatalf("unexpected mapping: %+v", out)
	}

	if out.ExitCode == nil || *out.ExitCode != 7 {
		t.Errorf("want exit code 7, got %+v", out.ExitCode)
	}

	if !out.CreatedAt.Equal(created.Truncate(time.Nanosecond)) {
		t.Errorf("want createdAt %v, got %v", created, out.CreatedAt)
	}
}

func TestJobNameOf(t *testing.T) {
	if got := jobNameOf(nil); got != "<unknown>" {
		t.Errorf("want <unknown> for nil job, got %q", got)
	}

	id := "build-123"
	if got := jobNameOf(&nomadapi.Job{ID: &id}); got != id {
		t.Errorf("want %q, got %q", id, got)
	}
}

// TestWrapNotFound_MapsHTTP404ToErrNotFound reproduces the live orphaned-job defect: after a dev
// Nomad agent restarts with its data dir wiped, ListAllocations/GetAllocation/JobEvaluations for a
// job dispatched against the old agent 404. Every call site must surface that as ErrNotFound (via
// errors.Is) so internal/dispatch can distinguish "Nomad no longer knows about this job" from a
// generic API failure.
func TestWrapNotFound_MapsHTTP404ToErrNotFound(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte("job not found"))
	}))
	defer srv.Close()

	c, err := New(srv.URL, "")
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	if _, err := c.ListAllocations(context.Background(), "missing-job"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("ListAllocations err = %v, want wrapped ErrNotFound", err)
	}
	if _, err := c.GetAllocation(context.Background(), "missing-alloc"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetAllocation err = %v, want wrapped ErrNotFound", err)
	}
	if _, err := c.JobEvaluations(context.Background(), "missing-job"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("JobEvaluations err = %v, want wrapped ErrNotFound", err)
	}
	if _, err := c.GetNode(context.Background(), "missing-node"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetNode err = %v, want wrapped ErrNotFound", err)
	}
}

// TestWrapNotFound_PassesThroughOtherErrors asserts a non-404 failure (e.g. Nomad itself erroring)
// is NOT misreported as ErrNotFound — only an actual 404 means "Nomad has no record of this".
func TestWrapNotFound_PassesThroughOtherErrors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte("boom"))
	}))
	defer srv.Close()

	c, err := New(srv.URL, "")
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	if _, err := c.ListAllocations(context.Background(), "job"); err == nil || errors.Is(err, ErrNotFound) {
		t.Fatalf("ListAllocations err = %v, want a non-nil, non-ErrNotFound error", err)
	}
}

func TestEvaluationFromAPI_MapsFailedTGAllocs(t *testing.T) {
	e := &nomadapi.Evaluation{
		Status:            "blocked",
		StatusDescription: "queued allocations still pending",
		FailedTGAllocs: map[string]*nomadapi.AllocationMetric{
			"main": {
				NodesEvaluated:     3,
				NodesAvailable:     map[string]int{"dc1": 3},
				ConstraintFiltered: map[string]int{"missing meta.pool=macos": 3},
				DimensionExhausted: map[string]int{"cpu": 1},
				ClassFiltered:      map[string]int{"linux": 2},
			},
			// A nil metric shouldn't happen in practice, but must not panic the mapping.
			"nilled": nil,
		},
	}

	out := evaluationFromAPI(e)

	if out.Status != "blocked" || out.StatusDescription != "queued allocations still pending" {
		t.Fatalf("unexpected top-level mapping: %+v", out)
	}
	main, ok := out.FailedTGAllocs["main"]
	if !ok {
		t.Fatalf("FailedTGAllocs missing %q: %+v", "main", out.FailedTGAllocs)
	}
	if main.NodesEvaluated != 3 || main.NodesAvailable["dc1"] != 3 {
		t.Errorf("main metric = %+v, want NodesEvaluated=3 NodesAvailable[dc1]=3", main)
	}
	if main.ConstraintFiltered["missing meta.pool=macos"] != 3 {
		t.Errorf("ConstraintFiltered = %+v", main.ConstraintFiltered)
	}
	if main.DimensionExhausted["cpu"] != 1 {
		t.Errorf("DimensionExhausted = %+v", main.DimensionExhausted)
	}
	if main.ClassFiltered["linux"] != 2 {
		t.Errorf("ClassFiltered = %+v", main.ClassFiltered)
	}
	if _, ok := out.FailedTGAllocs["nilled"]; ok {
		t.Errorf("nil metric should be skipped, got an entry for %q", "nilled")
	}
}

// A failed "source" prestart task leaves "main" with no exit code; the allocation says which
// task failed and how, instead of failing silently.
func TestAllocFromStub_NamesAFailedSiblingTask(t *testing.T) {
	stub := &nomadapi.AllocationListStub{
		ID:           "a1",
		ClientStatus: "failed",
		TaskStates: map[string]*nomadapi.TaskState{
			"main": {State: "dead", Failed: true, Events: []*nomadapi.TaskEvent{
				{Type: "Received"}, {Type: "Sibling Task Failed", DisplayMessage: "Task's sibling \"source\" failed"},
			}},
			"source": {State: "dead", Failed: true, Events: []*nomadapi.TaskEvent{
				{Type: "Started"}, {Type: "Terminated", ExitCode: 128, DisplayMessage: "Exit Code: 128"},
			}},
		},
	}
	out := allocFromStub(stub)
	if out.ExitCode != nil {
		t.Errorf("main never ran, so the job has no exit code; got %d", *out.ExitCode)
	}
	want := `task "source" failed with exit code 128: Exit Code: 128`
	if out.FailureReason != want {
		t.Errorf("FailureReason = %q, want %q", out.FailureReason, want)
	}

	// A main task that ran and exited keeps its own outcome.
	stub.TaskStates["main"].Events = []*nomadapi.TaskEvent{{Type: "Terminated", ExitCode: 1}}
	if out := allocFromStub(stub); out.FailureReason != "" || out.ExitCode == nil || *out.ExitCode != 1 {
		t.Errorf("a main task that exited must keep its own outcome, got %+v", out)
	}
}

func TestDrainNodeToReplace_MarksTheDrain(t *testing.T) {
	var body struct {
		DrainSpec    *struct{ Deadline time.Duration }
		MarkEligible bool
		Meta         map[string]string
	}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			fmt.Fprint(w, `[{"ID":"n1","Name":"linux-mac1-0","Status":"ready","SchedulingEligibility":"ineligible",
				"LastDrain":{"Status":"complete","StartedAt":"2026-12-24T14:42:55Z","Meta":{"grove.drain":"replace-vm"}}}]`)
			return
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		fmt.Fprint(w, `{}`)
	}))
	defer srv.Close()
	// A CA file of its own keeps the client off the machine's root store.
	ca := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := NewTLS(srv.URL, "token", TLS{CACert: ca})
	if err != nil {
		t.Fatal(err)
	}
	marked := c.(interface {
		DrainNodeToReplace(context.Context, string, time.Duration) error
		ListNodeSummaries(context.Context) ([]NodeSummary, error)
	})
	if err := marked.DrainNodeToReplace(context.Background(), "n1", time.Hour); err != nil {
		t.Fatal(err)
	}
	if body.DrainSpec == nil || body.DrainSpec.Deadline != time.Hour || body.MarkEligible || body.Meta["grove.drain"] != ReplaceDrain {
		t.Fatalf("request %+v", body)
	}
	nodes, err := marked.ListNodeSummaries(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(nodes) != 1 || nodes[0].Eligible || nodes[0].DrainReason != ReplaceDrain || nodes[0].DrainStatus != "complete" || nodes[0].DrainStartedAt.IsZero() {
		t.Fatalf("nodes %+v", nodes)
	}
}

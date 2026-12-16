package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gm2211/grove/internal/artifacts"
	"github.com/gm2211/grove/internal/joboutput"
	"github.com/gm2211/grove/internal/nomad"
)

// blockingFollowReader mimics what internal/nomad/client.go's real Logs implementation does for
// follow=true against an allocation whose task has already exited: Nomad's AllocFS Logs API keeps
// the connection open past task completion, so the reader hands back whatever was already
// captured and then blocks — never EOFing — until ctx is canceled, at which point Read returns
// ctx.Err() (mirroring the real client's ctx.Done() select case). Used to reproduce/verify the fix
// for the "curl .../logs?follow=1 hangs forever on a finished job" defect.
type blockingFollowReader struct {
	ctx  context.Context
	data []byte

	mu   sync.Mutex
	sent bool
}

func (r *blockingFollowReader) Read(p []byte) (int, error) {
	r.mu.Lock()
	if !r.sent {
		r.sent = true
		n := copy(p, r.data)
		r.mu.Unlock()
		if n > 0 {
			return n, nil
		}
	} else {
		r.mu.Unlock()
	}
	<-r.ctx.Done()
	return 0, r.ctx.Err()
}

func (r *blockingFollowReader) Close() error { return nil }

func ptrInt(n int) *int { return &n }

func ptrTime(t time.Time) *time.Time { return &t }

func newTestService(t *testing.T, nc *fakeNomad) Service {
	t.Helper()
	svc, err := New(nc, Options{allowLegacyShared: true, StorePath: filepath.Join(t.TempDir(), "jobs.json"), StatusTTL: time.Millisecond})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return svc
}

func TestSubmit_Validation(t *testing.T) {
	nc := &fakeNomad{}
	svc := newTestService(t, nc)

	cases := []struct {
		name string
		req  JobRequest
	}{
		{"missing kind", JobRequest{Pool: "linux", Script: "true"}},
		{"unknown kind", JobRequest{Kind: "bogus", Pool: "linux", Script: "true"}},
		{"no pool named and no pool to place it in", JobRequest{Kind: KindShell, Script: "true"}},
		{"missing script", JobRequest{Kind: KindShell, Pool: "linux"}},
		{"missing repo for build", JobRequest{Kind: KindBuild, Pool: "linux", Script: "true"}},
		{"missing repo for agent", JobRequest{Kind: KindAgent, Pool: "linux", Script: "true"}},
		{"sub-second timeout", JobRequest{Kind: KindShell, Pool: "linux", Script: "true", Timeout: Duration(500 * time.Millisecond)}},
		{"sub-second timeout just under 1s", JobRequest{Kind: KindShell, Pool: "linux", Script: "true", Timeout: Duration(999 * time.Millisecond)}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if _, _, err := svc.Submit(context.Background(), c.req); err == nil {
				t.Fatal("expected a validation error, got nil")
			}
		})
	}
	if len(nc.dispatchCalls) != 0 {
		t.Fatalf("Dispatch should not have been called, got %d calls", len(nc.dispatchCalls))
	}
}

// TestSubmit_RejectsSubSecondTimeout pins the exact error message a 0 < timeout < 1s request gets,
// and confirms a zero timeout (no timeout requested) and a timeout of exactly 1s are both fine —
// only the open sub-second gap is rejected.
func TestSubmit_RejectsSubSecondTimeout(t *testing.T) {
	nc := &fakeNomad{}
	svc := newTestService(t, nc)

	_, _, err := svc.Submit(context.Background(), JobRequest{
		Kind: KindShell, Pool: "linux", Script: "true", Timeout: Duration(100 * time.Millisecond),
	})
	if err == nil {
		t.Fatal("expected an error for a sub-second timeout")
	}
	wantMsg := `timeout must be at least 1s (send a duration string like "30m" or a number of seconds)`
	if !strings.Contains(err.Error(), wantMsg) {
		t.Fatalf("error = %q, want it to contain %q", err.Error(), wantMsg)
	}

	if _, _, err := svc.Submit(context.Background(), JobRequest{
		Kind: KindShell, Pool: "linux", Script: "true", Timeout: Duration(0),
	}); err != nil {
		t.Fatalf("zero timeout (no timeout) should be accepted: %v", err)
	}
	if _, _, err := svc.Submit(context.Background(), JobRequest{
		Kind: KindShell, Pool: "linux", Script: "true", Timeout: Duration(time.Second),
	}); err != nil {
		t.Fatalf("exactly 1s timeout should be accepted: %v", err)
	}
}

func TestSubmit_Success(t *testing.T) {
	nc := &fakeNomad{}
	svc := newTestService(t, nc)

	req := JobRequest{
		Kind:      KindAgent,
		Pool:      "linux",
		Repo:      "https://example.com/repo.git",
		Ref:       "main",
		Script:    "make test",
		Env:       map[string]string{"FOO": "bar"},
		Timeout:   Duration(30 * time.Second),
		Meta:      map[string]string{"bead": "123", "image": "golang:1.27"},
		Requester: "cli",
	}
	job, _, err := svc.Submit(context.Background(), req)
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	if job.Status != StatusPending {
		t.Errorf("status = %v, want pending", job.Status)
	}
	if job.ID == "" {
		t.Fatal("expected a non-empty job id")
	}

	if len(nc.dispatchCalls) != 1 {
		t.Fatalf("expected 1 Dispatch call, got %d", len(nc.dispatchCalls))
	}
	call := nc.dispatchCalls[0]
	if call.jobName != "grove-agent-linux" {
		t.Errorf("job name = %q, want grove-agent-linux", call.jobName)
	}
	if want := "grove-payload/1\n\nmake test"; string(call.payload) != want {
		t.Errorf("payload = %q, want %q", call.payload, want)
	}
	if call.meta["repo"] != req.Repo {
		t.Errorf("meta[repo] = %q", call.meta["repo"])
	}
	if call.meta["ref"] != "main" {
		t.Errorf("meta[ref] = %q", call.meta["ref"])
	}
	if call.meta["requester"] != "cli" {
		t.Errorf("meta[requester] = %q", call.meta["requester"])
	}
	if call.meta["timeout_seconds"] != "30" {
		t.Errorf("meta[timeout_seconds] = %q, want 30", call.meta["timeout_seconds"])
	}
	if _, ok := call.meta["image"]; ok {
		t.Errorf("a caller's Meta[image] must not reach Nomad meta, got %q", call.meta["image"])
	}
	if call.meta["task_image"] != "" {
		t.Errorf("meta[task_image] = %q, want the pool's runner image", call.meta["task_image"])
	}
	if !strings.HasPrefix(call.meta["artifact_prefix"], "jobs/") || !strings.HasSuffix(call.meta["artifact_prefix"], "/") {
		t.Errorf("artifact_prefix = %q, want jobs/<id>/", call.meta["artifact_prefix"])
	}

	var env map[string]string
	if err := json.Unmarshal([]byte(call.meta["env_json"]), &env); err != nil {
		t.Fatalf("env_json: %v", err)
	}
	if env["FOO"] != "bar" {
		t.Errorf("env_json[FOO] = %q", env["FOO"])
	}

	var meta map[string]string
	if err := json.Unmarshal([]byte(call.meta["grove_meta_json"]), &meta); err != nil {
		t.Fatalf("grove_meta_json: %v", err)
	}
	if meta["bead"] != "123" {
		t.Errorf("grove_meta_json[bead] = %q", meta["bead"])
	}
}

func TestSubmit_ShellDoesNotRequireRepo(t *testing.T) {
	nc := &fakeNomad{}
	svc := newTestService(t, nc)
	if _, _, err := svc.Submit(context.Background(), JobRequest{Kind: KindShell, Pool: "linux", Script: "echo hi"}); err != nil {
		t.Fatalf("Submit: %v", err)
	}
}

func TestSubmit_IdempotencyKey_ReturnsExistingWithoutRedispatch(t *testing.T) {
	nc := &fakeNomad{}
	svc := newTestService(t, nc)

	first, created1, err := svc.Submit(context.Background(), JobRequest{
		Kind: KindShell, Pool: "linux", Script: "true", IdempotencyKey: "orch:t1:r1",
	})
	if err != nil {
		t.Fatalf("Submit (first): %v", err)
	}
	if !created1 {
		t.Errorf("created (first) = false, want true")
	}

	second, created2, err := svc.Submit(context.Background(), JobRequest{
		Kind: KindShell, Pool: "linux", Script: "false", IdempotencyKey: "orch:t1:r1",
	})
	if err != nil {
		t.Fatalf("Submit (second): %v", err)
	}
	if created2 {
		t.Errorf("created (second) = true, want false")
	}
	if second.ID != first.ID {
		t.Errorf("second.ID = %q, want %q (same job)", second.ID, first.ID)
	}
	if len(nc.dispatchCalls) != 1 {
		t.Fatalf("expected 1 Dispatch call (no re-dispatch), got %d", len(nc.dispatchCalls))
	}
}

// Another caller reusing a key (argos's are predictable: "argos:<task>:<key>") must not be handed
// the first caller's job, nor block the first caller from dispatching its own.
func TestSubmit_IdempotencyKey_IsScopedToTheSubmitter(t *testing.T) {
	nc := &fakeNomad{}
	svc := newTestService(t, nc)

	squatted, _, err := svc.Submit(context.Background(), JobRequest{
		Kind: KindShell, Pool: "linux", Script: "true", IdempotencyKey: "argos:t1:k", SubmittedBy: "device:other",
	})
	if err != nil {
		t.Fatalf("Submit (other): %v", err)
	}
	mine, created, err := svc.Submit(context.Background(), JobRequest{
		Kind: KindShell, Pool: "linux", Script: "true", IdempotencyKey: "argos:t1:k", SubmittedBy: "tailscale:nARGOS",
	})
	if err != nil {
		t.Fatalf("Submit (argos): %v", err)
	}
	if !created || mine.ID == squatted.ID {
		t.Fatalf("argos got created=%v id=%q, want its own new job (not %q)", created, mine.ID, squatted.ID)
	}
	again, created, err := svc.Submit(context.Background(), JobRequest{
		Kind: KindShell, Pool: "linux", Script: "true", IdempotencyKey: "argos:t1:k", SubmittedBy: "tailscale:nARGOS",
	})
	if err != nil || created || again.ID != mine.ID {
		t.Fatalf("argos replay: created=%v id=%q err=%v, want replay of %q", created, again.ID, err, mine.ID)
	}
	if len(nc.dispatchCalls) != 2 {
		t.Fatalf("expected 2 Dispatch calls, got %d", len(nc.dispatchCalls))
	}
}

func TestSubmit_DifferentOrEmptyIdempotencyKeys_BothDispatch(t *testing.T) {
	nc := &fakeNomad{}
	svc := newTestService(t, nc)

	if _, created, err := svc.Submit(context.Background(), JobRequest{Kind: KindShell, Pool: "linux", Script: "true", IdempotencyKey: "key-a"}); err != nil || !created {
		t.Fatalf("Submit (key-a): created=%v err=%v", created, err)
	}
	if _, created, err := svc.Submit(context.Background(), JobRequest{Kind: KindShell, Pool: "linux", Script: "true", IdempotencyKey: "key-b"}); err != nil || !created {
		t.Fatalf("Submit (key-b): created=%v err=%v", created, err)
	}
	if _, created, err := svc.Submit(context.Background(), JobRequest{Kind: KindShell, Pool: "linux", Script: "true"}); err != nil || !created {
		t.Fatalf("Submit (no key, 1st): created=%v err=%v", created, err)
	}
	if _, created, err := svc.Submit(context.Background(), JobRequest{Kind: KindShell, Pool: "linux", Script: "true"}); err != nil || !created {
		t.Fatalf("Submit (no key, 2nd): created=%v err=%v", created, err)
	}
	if len(nc.dispatchCalls) != 4 {
		t.Fatalf("expected 4 Dispatch calls, got %d", len(nc.dispatchCalls))
	}
}

func TestGet_NotFound(t *testing.T) {
	nc := &fakeNomad{}
	svc := newTestService(t, nc)
	_, err := getInternalJob(t, svc, "nope")
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v, want ErrNotFound", err)
	}
}

func TestGet_ReconcilesFromAllocations(t *testing.T) {
	nc := &fakeNomad{}
	svc := newTestService(t, nc)

	job, _, err := svc.Submit(context.Background(), JobRequest{Kind: KindShell, Pool: "linux", Script: "true"})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}

	dispatchedJobID := nc.dispatchCalls[0].jobName + "/dispatch-1"
	exit := 0
	nc.allocationsByJob = map[string][]nomad.Allocation{
		dispatchedJobID: {
			{ID: "alloc-1", JobID: dispatchedJobID, ClientStatus: "complete", ExitCode: &exit, NodeName: "node-1", CreatedAt: time.Now()},
		},
	}

	got, err := getInternalJob(t, svc, job.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Status != StatusSuccess {
		t.Errorf("status = %v, want success", got.Status)
	}
	if got.AllocID != "alloc-1" {
		t.Errorf("allocID = %q, want alloc-1", got.AllocID)
	}
	if got.Node != "node-1" {
		t.Errorf("node = %q, want node-1", got.Node)
	}
}

func TestGet_FailedExitCodeMapsToFailed(t *testing.T) {
	nc := &fakeNomad{}
	svc := newTestService(t, nc)

	job, _, err := svc.Submit(context.Background(), JobRequest{Kind: KindShell, Pool: "linux", Script: "false"})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	dispatchedJobID := nc.dispatchCalls[0].jobName + "/dispatch-1"
	exit := 1
	nc.allocationsByJob = map[string][]nomad.Allocation{
		dispatchedJobID: {{ID: "alloc-1", ClientStatus: "complete", ExitCode: &exit, CreatedAt: time.Now()}},
	}

	got, err := getInternalJob(t, svc, job.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Status != StatusFailed {
		t.Errorf("status = %v, want failed", got.Status)
	}
}

func TestGet_ExitCode124MapsToTimedOut(t *testing.T) {
	nc := &fakeNomad{}
	svc := newTestService(t, nc)

	job, _, err := svc.Submit(context.Background(), JobRequest{Kind: KindShell, Pool: "linux", Script: "sleep 999"})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	dispatchedJobID := nc.dispatchCalls[0].jobName + "/dispatch-1"
	exit := 124
	nc.allocationsByJob = map[string][]nomad.Allocation{
		dispatchedJobID: {{ID: "alloc-1", ClientStatus: "complete", ExitCode: &exit, CreatedAt: time.Now()}},
	}

	got, err := getInternalJob(t, svc, job.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if !got.TimedOut {
		t.Errorf("TimedOut = false, want true for exit code 124")
	}
}

func TestGet_SignalPopulatesHumanName(t *testing.T) {
	nc := &fakeNomad{}
	svc := newTestService(t, nc)

	job, _, err := svc.Submit(context.Background(), JobRequest{Kind: KindShell, Pool: "linux", Script: "true"})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	dispatchedJobID := nc.dispatchCalls[0].jobName + "/dispatch-1"
	exit := 137
	sig := 9
	nc.allocationsByJob = map[string][]nomad.Allocation{
		dispatchedJobID: {{ID: "alloc-1", ClientStatus: "complete", ExitCode: &exit, Signal: &sig, CreatedAt: time.Now()}},
	}

	got, err := getInternalJob(t, svc, job.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Signal == nil || *got.Signal != "SIGKILL" {
		t.Errorf("Signal = %v, want SIGKILL", got.Signal)
	}
}

func TestGet_LostAllocationSetsFailureReason(t *testing.T) {
	nc := &fakeNomad{}
	svc := newTestService(t, nc)

	// A job that allows a rerun is rescheduled instead (reschedule_test.go).
	noRetry := false
	job, _, err := svc.Submit(context.Background(), JobRequest{Kind: KindShell, Pool: "linux", Script: "true", RetryLost: &noRetry})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	dispatchedJobID := nc.dispatchCalls[0].jobName + "/dispatch-1"
	nc.allocationsByJob = map[string][]nomad.Allocation{
		dispatchedJobID: {{ID: "alloc-1", ClientStatus: "lost", CreatedAt: time.Now()}},
	}

	got, err := getInternalJob(t, svc, job.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Status != StatusLost {
		t.Fatalf("status = %v, want lost", got.Status)
	}
	if got.FailureReason == nil || *got.FailureReason == "" {
		t.Errorf("FailureReason = %v, want non-empty for a lost allocation", got.FailureReason)
	}
}

func TestGet_InfraFaultSetsFailureReasonFromNomadEvent(t *testing.T) {
	nc := &fakeNomad{}
	svc := newTestService(t, nc)

	job, _, err := svc.Submit(context.Background(), JobRequest{Kind: KindShell, Pool: "linux", Script: "true"})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	dispatchedJobID := nc.dispatchCalls[0].jobName + "/dispatch-1"
	nc.allocationsByJob = map[string][]nomad.Allocation{
		dispatchedJobID: {{ID: "alloc-1", ClientStatus: "failed", FailureReason: "failed to pull image", CreatedAt: time.Now()}},
	}

	got, err := getInternalJob(t, svc, job.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.FailureReason == nil || *got.FailureReason != "failed to pull image" {
		t.Errorf("FailureReason = %v, want %q", got.FailureReason, "failed to pull image")
	}
}

func TestGet_PopulatesPlacementFromNode(t *testing.T) {
	nc := &fakeNomad{
		nodesByID: map[string]nomad.Node{
			"node-1": {ID: "node-1", Name: "linux-mac1-0", Meta: map[string]string{"vm": "linux-mac1-0", "host": "mac1"}},
		},
	}
	svc := newTestService(t, nc)

	job, _, err := svc.Submit(context.Background(), JobRequest{Kind: KindShell, Pool: "linux", Script: "true"})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	dispatchedJobID := nc.dispatchCalls[0].jobName + "/dispatch-1"
	exit := 0
	nc.allocationsByJob = map[string][]nomad.Allocation{
		dispatchedJobID: {{ID: "alloc-1", NodeID: "node-1", ClientStatus: "complete", ExitCode: &exit, CreatedAt: time.Now()}},
	}

	got, err := getInternalJob(t, svc, job.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Placement == nil {
		t.Fatal("Placement = nil, want populated")
	}
	if got.Placement.AllocID != "alloc-1" || got.Placement.NodeID != "node-1" {
		t.Errorf("Placement = %+v, want AllocID=alloc-1 NodeID=node-1", got.Placement)
	}
	if got.Placement.VMID != "linux-mac1-0" || got.Placement.WorkerID != "mac1" {
		t.Errorf("Placement = %+v, want VMID=linux-mac1-0 WorkerID=mac1", got.Placement)
	}
}

func TestList_ReturnsAllJobs(t *testing.T) {
	nc := &fakeNomad{}
	svc := newTestService(t, nc)
	for i := 0; i < 3; i++ {
		if _, _, err := svc.Submit(context.Background(), JobRequest{Kind: KindShell, Pool: "linux", Script: "true"}); err != nil {
			t.Fatalf("Submit: %v", err)
		}
	}
	jobs, err := svc.List(context.Background())
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(jobs) != 3 {
		t.Fatalf("len(jobs) = %d, want 3", len(jobs))
	}
}

func TestCancel_MarksCanceledAndStopsQuerying(t *testing.T) {
	nc := &fakeNomad{}
	svc := newTestService(t, nc)

	job, _, err := svc.Submit(context.Background(), JobRequest{Kind: KindShell, Pool: "linux", Script: "true"})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}

	if err := svc.Cancel(context.Background(), job.ID); err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	if len(nc.stopCalls) != 1 {
		t.Fatalf("expected 1 StopJob call, got %d", len(nc.stopCalls))
	}

	got, err := getInternalJob(t, svc, job.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Status != StatusCanceled {
		t.Errorf("status = %v, want canceled", got.Status)
	}

	// A terminal (canceled) job must never be re-queried against Nomad.
	nc.allocationsErr = errors.New("must not be called for a terminal job")
	if _, err := getInternalJob(t, svc, job.ID); err != nil {
		t.Fatalf("Get after cancel unexpectedly queried nomad: %v", err)
	}
}

func TestCancel_NotFound(t *testing.T) {
	nc := &fakeNomad{}
	svc := newTestService(t, nc)
	if err := svc.Cancel(context.Background(), "nope"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v, want ErrNotFound", err)
	}
}

func TestStore_PersistsAcrossRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "jobs.json")
	nc := &fakeNomad{}
	svc1, err := New(nc, Options{allowLegacyShared: true, StorePath: path})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	job, _, err := svc1.Submit(context.Background(), JobRequest{Kind: KindShell, Pool: "linux", Script: "true"})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}

	svc2, err := New(nc, Options{allowLegacyShared: true, StorePath: path})
	if err != nil {
		t.Fatalf("New (restart): %v", err)
	}
	got, err := svc2.Get(context.Background(), job.ID)
	if err != nil {
		t.Fatalf("Get after restart: %v", err)
	}
	if got.ID != job.ID {
		t.Errorf("id after restart = %q, want %q", got.ID, job.ID)
	}
}

func TestLogs_MergesStdoutAndStderr_Denied(t *testing.T) {
	assertLogsDenied(t)
}

func TestLogs_NoAllocationYet_Denied(t *testing.T) {
	assertLogsDenied(t)
}

func TestLogLines_TagsStreamPerLine_Denied(t *testing.T) {
	assertLogsDenied(t)
}

func TestGet_PopulatesArtifactsOnTerminalStatus(t *testing.T) {
	nc := &fakeNomad{}
	fa := &fakeArtifacts{
		objectsByPrefix: map[string][]artifacts.Object{},
	}
	svc, err := New(nc, Options{allowLegacyShared: true,
		StorePath: filepath.Join(t.TempDir(), "jobs.json"),
		StatusTTL: time.Millisecond,
		Artifacts: fa,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	job, _, err := svc.Submit(context.Background(), JobRequest{Kind: KindAgent, Pool: "linux", Repo: "https://example.com/repo.git", Script: "true"})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}

	prefix := artifactPrefix(job.ID)
	fa.objectsByPrefix[prefix] = []artifacts.Object{
		{Path: "out.bin", Size: 42, ContentType: "application/octet-stream"},
	}

	dispatchedJobID := nc.dispatchCalls[0].jobName + "/dispatch-1"
	exit := 0
	nc.allocationsByJob = map[string][]nomad.Allocation{
		dispatchedJobID: {{ID: "alloc-1", ClientStatus: "complete", ExitCode: &exit, CreatedAt: time.Now()}},
	}

	got, err := getInternalJob(t, svc, job.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if len(got.Artifacts) != 0 || len(fa.listCalls) != 0 {
		t.Fatal("artifact metadata was accessed")
	}

	// A second Get shouldn't re-list — Artifacts are already populated.
	if _, err := getInternalJob(t, svc, job.ID); err != nil {
		t.Fatalf("Get (second): %v", err)
	}
	if len(fa.listCalls) != 0 {
		t.Errorf("listCalls after second Get = %d, want still 1 (terminal job, no re-list)", len(fa.listCalls))
	}
}

func TestLogLines_NoAllocationYet_Denied(t *testing.T) {
	assertLogsDenied(t)
}

// newTestServiceWithOpts is like newTestService but lets the caller tweak Options (e.g.
// AllocationPollInterval, Pools) before New is called.
func newTestServiceWithOpts(t *testing.T, nc *fakeNomad, opts Options) Service {
	t.Helper()
	opts.StorePath = filepath.Join(t.TempDir(), "jobs.json")
	if opts.AttemptsDir == "" {
		opts.AttemptsDir = t.TempDir()
	}
	if opts.StatusTTL <= 0 {
		opts.StatusTTL = time.Millisecond
	}
	svc, err := New(nc, opts)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return svc
}

// Prior stream/lookup behavior is superseded by unconditional output quarantine.
func TestLogs_FollowWaitsForAllocation_Denied(t *testing.T) {
	assertLogsDenied(t)
}

// Prior stream/lookup behavior is superseded by unconditional output quarantine.
func TestLogs_FollowGivesUpAtContextDeadline_Denied(t *testing.T) {
	assertLogsDenied(t)
}

// Prior stream/lookup behavior is superseded by unconditional output quarantine.
func TestLogs_FollowOnAlreadyTerminalJobDoesNotHang_Denied(t *testing.T) {
	assertLogsDenied(t)
}

// Prior stream/lookup behavior is superseded by unconditional output quarantine.
func TestLogLines_FollowAndNoFollowAgreeOnTerminalJob_Denied(t *testing.T) {
	assertLogsDenied(t)
}

func slicesEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// Prior stream/lookup behavior is superseded by unconditional output quarantine.
func TestLogs_FollowEndsPromptlyWhenJobBecomesTerminal_Denied(t *testing.T) {
	assertLogsDenied(t)
}

// Prior stream/lookup behavior is superseded by unconditional output quarantine.
func TestLogLines_FollowEndsPromptlyWhenJobBecomesTerminal_Denied(t *testing.T) {
	assertLogsDenied(t)
}

func TestSubmit_RejectsResourceHintExceedingPoolDefaults(t *testing.T) {
	nc := &fakeNomad{}
	svc := newTestServiceWithOpts(t, nc, Options{allowLegacyShared: true, Pools: []PoolConfig{{Name: "macos", CPU: 500, Memory: 1024}}})

	_, _, err := svc.Submit(context.Background(), JobRequest{
		Kind: KindShell, Pool: "macos", Script: "true",
		Resources: &ResourceHint{CPU: 4000},
	})
	if err == nil {
		t.Fatal("expected an error for a resources hint exceeding the pool's job CPU default")
	}
	if len(nc.dispatchCalls) != 0 {
		t.Errorf("dispatchCalls = %d, want 0 — an over-budget request should never be dispatched", len(nc.dispatchCalls))
	}
}

func TestSubmit_AcceptsResourceHintWithinPoolDefaults(t *testing.T) {
	nc := &fakeNomad{}
	svc := newTestServiceWithOpts(t, nc, Options{allowLegacyShared: true, Pools: []PoolConfig{{Name: "macos", CPU: 500, Memory: 1024}}})

	job, _, err := svc.Submit(context.Background(), JobRequest{
		Kind: KindShell, Pool: "macos", Script: "true",
		Resources: &ResourceHint{CPU: 250, Memory: 512},
	})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	if job == nil {
		t.Fatal("expected a job")
	}
}

// TestGet_OrphanedNomadJobMarksLost reproduces the live defect: job b1a0ea873e6e3ad3 sat pending
// forever because the dev Nomad agent it was dispatched against restarted with its data dir wiped
// — its dispatched Nomad job no longer exists, so ListAllocations 404s. Get must recognize that
// (via errors.Is(err, nomad.ErrNotFound)) and mark the job StatusLost with an explanatory
// FailureReason + FinishedAt, rather than surfacing the 404 as an opaque error or leaving the job
// stuck pending.
func TestGet_OrphanedNomadJobMarksLost(t *testing.T) {
	nc := &fakeNomad{}
	svc := newTestService(t, nc)

	job, _, err := svc.Submit(context.Background(), JobRequest{Kind: KindShell, Pool: "linux", Script: "true"})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}

	nc.allocationsErr = fmt.Errorf("job not found: %w", nomad.ErrNotFound)

	got, err := getInternalJob(t, svc, job.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Status != StatusLost {
		t.Fatalf("status = %v, want lost", got.Status)
	}
	if got.FailureReason == nil || !strings.Contains(*got.FailureReason, "not found") {
		t.Errorf("FailureReason = %v, want it to mention the job wasn't found", got.FailureReason)
	}
	if got.FinishedAt == nil {
		t.Error("FinishedAt = nil, want set once a job is marked lost")
	}

	// The job is now terminal — a further Get must never re-query Nomad for it.
	nc.allocationsErr = errors.New("must not be called for a terminal (lost) job")
	if _, err := getInternalJob(t, svc, job.ID); err != nil {
		t.Fatalf("Get after orphan-detection unexpectedly re-queried nomad: %v", err)
	}
}

// TestGet_StuckPendingPastTimeoutMarksLost covers a job Nomad still knows about but never placed
// (fleet full for the pool, or an unmatchable constraint) — it must stop reporting pending forever
// once Options.PendingTimeout elapses.
func TestGet_StuckPendingPastTimeoutMarksLost(t *testing.T) {
	nc := &fakeNomad{} // ListAllocations always returns empty — no allocation ever appears.
	svc := newTestServiceWithOpts(t, nc, Options{allowLegacyShared: true, PendingTimeout: time.Millisecond})

	job, _, err := svc.Submit(context.Background(), JobRequest{Kind: KindShell, Pool: "linux", Script: "true"})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}

	time.Sleep(5 * time.Millisecond)

	got, err := getInternalJob(t, svc, job.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Status != StatusLost {
		t.Fatalf("status = %v, want lost", got.Status)
	}
	if got.FailureReason == nil || !strings.Contains(*got.FailureReason, "no allocation within") {
		t.Errorf("FailureReason = %v, want it to mention the pending timeout", got.FailureReason)
	}
	if len(nc.stopCalls) != 1 || !nc.stopCalls[0].purge {
		t.Errorf("stop calls = %+v, want the unplaced Nomad job stopped and purged once", nc.stopCalls)
	}
}

// TestGet_StuckPendingStopFailsStaysPending: if the unplaced Nomad job can't be stopped, the job
// isn't marked lost yet, or the Nomad job would leak and run later, unwatched.
func TestGet_StuckPendingStopFailsStaysPending(t *testing.T) {
	nc := &fakeNomad{stopErr: errors.New("nomad down")}
	svc := newTestServiceWithOpts(t, nc, Options{allowLegacyShared: true, PendingTimeout: time.Millisecond})

	job, _, err := svc.Submit(context.Background(), JobRequest{Kind: KindShell, Pool: "linux", Script: "true"})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	time.Sleep(5 * time.Millisecond)

	if _, err := getInternalJob(t, svc, job.ID); err == nil {
		t.Fatal("Get should report the failed stop")
	}
	nc.stopErr = nil
	got, err := getInternalJob(t, svc, job.ID)
	if err != nil || got.Status != StatusLost {
		t.Fatalf("after Nomad recovers: status=%v err=%v, want lost", got, err)
	}
}

// TestRunReconciler_StopsLeakedUnplacedJobs covers jobs an older grove marked lost for never being
// placed without stopping their Nomad job.
func TestRunReconciler_StopsLeakedUnplacedJobs(t *testing.T) {
	nc := &fakeNomad{}
	svc := newTestServiceWithOpts(t, nc, Options{allowLegacyShared: true})
	reason := pendingTimeoutReason(30 * time.Minute)
	other := "nomad job x not found (server restarted or job purged)"
	impl := svc.(*service)
	for i, r := range []*string{&reason, &other} {
		rec := &record{Job: Job{ID: fmt.Sprintf("j%d", i), Status: StatusLost, FailureReason: r}, NomadJobID: fmt.Sprintf("grove-shell-linux/dispatch-%d", i)}
		if err := impl.store.put(rec); err != nil {
			t.Fatal(err)
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_ = svc.RunReconciler(ctx, time.Hour)

	if len(nc.stopCalls) != 1 || nc.stopCalls[0].jobID != "grove-shell-linux/dispatch-0" || !nc.stopCalls[0].purge {
		t.Fatalf("stop calls = %+v, want only the never-placed job's Nomad job purged", nc.stopCalls)
	}
}

// TestGet_PendingWithinTimeoutStaysPending guards against a false-positive: a freshly submitted job
// that just hasn't been placed yet (well within PendingTimeout) must stay pending, not lost.
func TestGet_PendingWithinTimeoutStaysPending(t *testing.T) {
	nc := &fakeNomad{}
	svc := newTestServiceWithOpts(t, nc, Options{allowLegacyShared: true, PendingTimeout: time.Hour})

	job, _, err := svc.Submit(context.Background(), JobRequest{Kind: KindShell, Pool: "linux", Script: "true"})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}

	got, err := getInternalJob(t, svc, job.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Status != StatusPending {
		t.Fatalf("status = %v, want pending", got.Status)
	}
}

// TestGet_PendingReasonFromBlockedEvaluation covers the pending-placement diagnostics: a pending
// job's Get should surface Nomad's blocked-evaluation metrics (constraint filtered / dimension
// exhausted / class filtered / nodes available) as a human-readable Job.PendingReason.
func TestGet_PendingReasonFromBlockedEvaluation(t *testing.T) {
	nc := &fakeNomad{}
	svc := newTestService(t, nc)

	job, _, err := svc.Submit(context.Background(), JobRequest{Kind: KindShell, Pool: "macos", Script: "true"})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	dispatchedJobID := nc.dispatchCalls[0].jobName + "/dispatch-1"
	nc.evaluationsByJob = map[string][]nomad.Evaluation{
		dispatchedJobID: {
			{
				Status:            "blocked",
				StatusDescription: "queued allocations still pending",
				FailedTGAllocs: map[string]nomad.AllocationMetric{
					"main": {
						NodesEvaluated:     2,
						NodesAvailable:     map[string]int{"dc1": 2},
						DimensionExhausted: map[string]int{"cpu": 2},
					},
				},
			},
		},
	}

	got, err := getInternalJob(t, svc, job.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Status != StatusPending {
		t.Fatalf("status = %v, want pending", got.Status)
	}
	if got.PendingReason == "" {
		t.Fatal("PendingReason = \"\", want a non-empty reason derived from the blocked evaluation")
	}
	if !strings.Contains(got.PendingReason, "resources exhausted") || !strings.Contains(got.PendingReason, "cpu=2") {
		t.Errorf("PendingReason = %q, want it to mention the exhausted cpu dimension", got.PendingReason)
	}
}

// TestGet_PendingReasonEmptyWithoutEvaluations covers the common case (no evaluations recorded
// yet, or none blocked) — PendingReason must stay empty rather than reporting something bogus.
func TestGet_PendingReasonEmptyWithoutEvaluations(t *testing.T) {
	nc := &fakeNomad{}
	svc := newTestService(t, nc)

	job, _, err := svc.Submit(context.Background(), JobRequest{Kind: KindShell, Pool: "linux", Script: "true"})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}

	got, err := getInternalJob(t, svc, job.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.PendingReason != "" {
		t.Errorf("PendingReason = %q, want empty with no recorded evaluations", got.PendingReason)
	}
}

// TestGet_PendingReasonClearedOnceRunning ensures a stale PendingReason from an earlier pending
// poll doesn't linger once the job actually starts running.
func TestGet_PendingReasonClearedOnceRunning(t *testing.T) {
	nc := &fakeNomad{}
	svc := newTestService(t, nc)

	job, _, err := svc.Submit(context.Background(), JobRequest{Kind: KindShell, Pool: "macos", Script: "true"})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	dispatchedJobID := nc.dispatchCalls[0].jobName + "/dispatch-1"
	nc.evaluationsByJob = map[string][]nomad.Evaluation{
		dispatchedJobID: {{
			Status: "blocked",
			FailedTGAllocs: map[string]nomad.AllocationMetric{
				"main": {NodesEvaluated: 1, DimensionExhausted: map[string]int{"cpu": 1}},
			},
		}},
	}
	if got, err := getInternalJob(t, svc, job.ID); err != nil || got.PendingReason == "" {
		t.Fatalf("Get (pending): got=%+v err=%v, want a non-empty PendingReason", got, err)
	}

	nc.allocationsByJob = map[string][]nomad.Allocation{
		dispatchedJobID: {{ID: "alloc-1", ClientStatus: "running", CreatedAt: time.Now()}},
	}
	time.Sleep(2 * time.Millisecond) // let the newTestService StatusTTL cache entry from the pending Get expire
	got, err := getInternalJob(t, svc, job.ID)
	if err != nil {
		t.Fatalf("Get (running): %v", err)
	}
	if got.Status != StatusRunning {
		t.Fatalf("status = %v, want running", got.Status)
	}
	if got.PendingReason != "" {
		t.Errorf("PendingReason = %q, want cleared once running", got.PendingReason)
	}
}

// TestRunReconciler_MarksOrphanedJobLostWithoutAnyGetCall is the periodic-sweep counterpart to
// TestGet_OrphanedNomadJobMarksLost: nothing calls Get/List for the job — RunReconciler's own tick
// must reconcile it (and thus detect the 404 and mark it lost) on its own.
func TestRunReconciler_MarksOrphanedJobLostWithoutAnyGetCall(t *testing.T) {
	nc := &fakeNomad{}
	svc := newTestService(t, nc)

	job, _, err := svc.Submit(context.Background(), JobRequest{Kind: KindShell, Pool: "linux", Script: "true"})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	nc.allocationsErr = nomad.ErrNotFound

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- svc.RunReconciler(ctx, time.Millisecond) }()

	deadline := time.After(2 * time.Second)
	for {
		rec, ok := svc.(*service).store.get(job.ID)
		if ok && rec.Status == StatusLost {
			break
		}
		select {
		case <-deadline:
			cancel()
			t.Fatal("timed out waiting for RunReconciler to mark the orphaned job lost")
		case <-time.After(5 * time.Millisecond):
		}
	}
	cancel()
	<-done
}

func TestSubmit_ResourceHintIgnoredForUnknownPool(t *testing.T) {
	nc := &fakeNomad{}
	// No Options.Pools configured at all — the service has nothing to validate against, so any
	// hint is accepted rather than rejecting every request with resources set.
	svc := newTestService(t, nc)

	_, _, err := svc.Submit(context.Background(), JobRequest{
		Kind: KindShell, Pool: "linux", Script: "true",
		Resources: &ResourceHint{CPU: 999999},
	})
	if err != nil {
		t.Fatalf("Submit: %v, want no error when the service has no pool config to validate against", err)
	}
}

// TestGet_SealedPoolExit125IsLost: `grove sandbox run` exits 125 when the sealed VM it drives a
// job in stops answering. That means lost for a sealed pool's job, and nothing special elsewhere.
func TestGet_SealedPoolExit125IsLost(t *testing.T) {
	for _, isolated := range []bool{true, false} {
		nc := &fakeNomad{}
		svc := newTestServiceWithOpts(t, nc, Options{allowLegacyShared: true, Pools: []PoolConfig{{Name: "linux", Isolated: isolated}}})
		job, _, err := svc.Submit(context.Background(), JobRequest{Kind: KindShell, Pool: "linux", Script: "true"})
		if err != nil {
			t.Fatalf("Submit: %v", err)
		}
		exit := 125
		nc.allocationsByJob = map[string][]nomad.Allocation{
			nc.dispatchCalls[0].jobName + "/dispatch-1": {{ID: "alloc-1", ClientStatus: "complete", ExitCode: &exit, CreatedAt: time.Now()}},
		}
		got, err := getInternalJob(t, svc, job.ID)
		if err != nil {
			t.Fatalf("Get: %v", err)
		}
		want := StatusFailed
		if isolated {
			want = StatusLost
		}
		if got.Status != want {
			t.Errorf("isolated=%v: status = %v, want %v", isolated, got.Status, want)
		}
		if isolated && (got.FailureReason == nil || !strings.Contains(*got.FailureReason, "sealed VM")) {
			t.Errorf("failure reason = %v, want it to name the sealed VM", got.FailureReason)
		}
	}
}

func assertLogsDenied(t *testing.T) {
	t.Helper()
	svc := &service{} // No Nomad client or store: neither may be accessed.
	for _, id := range []string{"", "missing", "historical"} {
		for _, follow := range []bool{false, true} {
			rc, err := svc.Logs(context.Background(), id, follow)
			if rc != nil || !errors.Is(err, joboutput.ErrDisabled) {
				t.Fatal("log reader not quarantined")
			}
			lines, err := svc.LogLines(context.Background(), id, follow)
			if lines != nil || !errors.Is(err, joboutput.ErrDisabled) {
				t.Fatal("structured log reader not quarantined")
			}
		}
	}
}

// getInternalJob keeps tests of internal scheduling diagnostics independent from
// the public output quarantine. Every call first checks the public reader.
func getInternalJob(t *testing.T, svc Service, id string) (*Job, error) {
	t.Helper()
	exposed, err := svc.Get(context.Background(), id)
	if err != nil {
		return nil, err
	}
	if len(exposed.Artifacts) != 0 || exposed.Meta != nil || exposed.FailureReason != nil || exposed.PendingReason != "" || exposed.Signal != nil {
		t.Fatal("public job reader leaked output metadata")
	}
	for _, a := range exposed.Attempts {
		if a.Reason != "" {
			t.Fatal("attempt reason leaked")
		}
	}
	for _, e := range exposed.Evictions {
		if e.Reason != "" {
			t.Fatal("eviction reason leaked")
		}
	}
	rec, ok := svc.(*service).store.get(id)
	if !ok {
		t.Fatal("reconciled record missing")
	}
	return &rec.Job, nil
}

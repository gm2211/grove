package mcp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/gm2211/grove/internal/apiclient"
	"github.com/gm2211/grove/internal/compute"
	"github.com/gm2211/grove/internal/dispatch"
	"github.com/gm2211/grove/internal/server"
	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// handlers holds the dependencies every tool/resource/prompt handler needs. Keeping them as
// methods on a small struct (rather than closures) makes them directly callable from tests
// without spinning up a real *mcpsdk.Server or stdio transport.
type handlers struct {
	client *apiclient.Client
}

// --- grove_fleet -------------------------------------------------------------------------

type fleetArgs struct{}

func (h *handlers) fleet(ctx context.Context, _ *mcpsdk.CallToolRequest, _ fleetArgs) (*mcpsdk.CallToolResult, *FleetSummary, error) {
	fleet, err := h.client.Fleet(ctx)
	if err != nil {
		return nil, nil, err
	}
	jobs, jerr := h.client.ListJobs(ctx)
	if jerr != nil {
		jobs = nil // fall back to node alloc counts; fleet is still useful without job data
	}
	return nil, summarizeFleet(fleet, jobs), nil
}

// --- grove_compute -----------------------------------------------------------------------

type computeArgs struct{}

func (h *handlers) compute(ctx context.Context, _ *mcpsdk.CallToolRequest, _ computeArgs) (*mcpsdk.CallToolResult, *server.ComputeResponse, error) {
	resp, err := h.client.Compute(ctx)
	if err != nil {
		return nil, nil, err
	}
	return nil, resp, nil
}

// --- grove_run -----------------------------------------------------------------------------

type runArgs struct {
	Pool           string            `json:"pool,omitempty" jsonschema:"optional: leave empty and grove places the job from its description; name a pool only for a sealed one (see grove_fleet)"`
	Script         string            `json:"script" jsonschema:"bash script to run with bash -eo pipefail"`
	Repo           string            `json:"repo,omitempty" jsonschema:"git URL to clone before running the script; omit for a bare shell job"`
	Ref            string            `json:"ref,omitempty" jsonschema:"commit SHA, branch, or tag to check out (used with repo)"`
	Env            map[string]string `json:"env,omitempty" jsonschema:"environment variables to inject into the job"`
	TimeoutSeconds int               `json:"timeout_seconds,omitempty" jsonschema:"job timeout in seconds; 0 uses the server default"`
	Kind           string            `json:"kind,omitempty" jsonschema:"job kind: shell (default), build, or agent"`
	Wait           *bool             `json:"wait,omitempty" jsonschema:"poll until the job reaches a terminal state and return its result; default true"`
	Xcode          bool              `json:"xcode,omitempty" jsonschema:"run in a macOS VM that has Xcode; only on a pool that shares one (fleet.yaml hostXcode)"`
	TailLines      int               `json:"tail_lines,omitempty" jsonschema:"trailing log lines to include in the result when wait is true; default 200"`
	GPU            string            `json:"gpu,omitempty" jsonschema:"run on a GPU: cuda, metal or any; call grove_compute first to see which GPUs exist and how much memory each can use"`
	GPUMemoryGiB   float64           `json:"gpu_memory_gib,omitempty" jsonschema:"least GPU memory the job needs in GiB (implies gpu any); refused with the largest available when nothing fits"`
	GPUPrefer      string            `json:"gpu_prefer,omitempty" jsonschema:"when several GPUs fit: fast (default: a dedicated NVIDIA card before Apple unified memory) or big (most memory)"`
}

type runResult struct {
	JobID           string  `json:"job_id"`
	Status          string  `json:"status,omitempty"`
	ExitCode        *int    `json:"exit_code,omitempty"`
	Node            string  `json:"node,omitempty"`
	DurationSeconds float64 `json:"duration_seconds,omitempty"`
	LogTail         string  `json:"log_tail,omitempty"`
	TimedOutWaiting bool    `json:"timed_out_waiting,omitempty"`
	// PendingReason and QueuedUntil say why a job that is still pending has not started: it is
	// queued for a free worker or a snoozed one, not failing.
	PendingReason string `json:"pending_reason,omitempty"`
	QueuedUntil   string `json:"queued_until,omitempty"`
}

// pollInterval is how often grove_run polls job status while waiting.
var pollInterval = 2 * time.Second

// maxWait caps how long grove_run will wait even if the caller asks for longer, so a stuck job
// can't wedge the MCP tool call forever.
const maxWait = 30 * time.Minute

func (h *handlers) run(ctx context.Context, req *mcpsdk.CallToolRequest, args runArgs) (*mcpsdk.CallToolResult, *runResult, error) {
	if strings.TrimSpace(args.Script) == "" {
		return nil, nil, errors.New("script is required")
	}

	kind := dispatch.KindShell
	if args.Kind != "" {
		kind = dispatch.Kind(args.Kind)
	}

	var timeout time.Duration
	if args.TimeoutSeconds > 0 {
		timeout = time.Duration(args.TimeoutSeconds) * time.Second
	}

	requester := "mcp"
	if req != nil {
		if ci := req.ClientInfo(); ci != nil && ci.Name != "" {
			requester = "mcp:" + ci.Name
		}
	}

	var gpu *compute.Request
	if args.GPU != "" || args.GPUMemoryGiB != 0 || args.GPUPrefer != "" {
		gpu = &compute.Request{Backend: compute.Backend(args.GPU), MinMemoryGiB: args.GPUMemoryGiB, Prefer: compute.Prefer(args.GPUPrefer)}
		if err := gpu.Validate(); err != nil {
			return nil, nil, err
		}
	}

	jobReq := dispatch.JobRequest{
		Kind:      kind,
		Pool:      args.Pool,
		Repo:      args.Repo,
		Ref:       args.Ref,
		Script:    args.Script,
		Env:       args.Env,
		Timeout:   dispatch.Duration(timeout),
		Requester: requester,
		Xcode:     args.Xcode,
		GPU:       gpu,
	}

	jobID, err := h.client.SubmitJob(ctx, jobReq)
	if err != nil {
		return nil, nil, fmt.Errorf("submit job: %w", err)
	}

	wait := true
	if args.Wait != nil {
		wait = *args.Wait
	}
	if !wait {
		return nil, &runResult{JobID: jobID}, nil
	}

	tailLines := args.TailLines
	if tailLines <= 0 {
		tailLines = 200
	}

	waitFor := timeout
	if waitFor <= 0 || waitFor > maxWait {
		waitFor = maxWait
	}

	return h.awaitJob(ctx, req, jobID, tailLines, waitFor)
}

// awaitJob polls a job until it reaches a terminal status or waitFor elapses, sending MCP
// progress notifications on the way if the caller attached a progress token.
func (h *handlers) awaitJob(ctx context.Context, req *mcpsdk.CallToolRequest, jobID string, tailLines int, waitFor time.Duration) (*mcpsdk.CallToolResult, *runResult, error) {
	deadline := time.Now().Add(waitFor)
	var progressToken any
	var session *mcpsdk.ServerSession
	if req != nil {
		progressToken = req.Params.GetProgressToken()
		session = req.Session
	}

	var elapsed float64
	for attempt := 0; ; attempt++ {
		job, err := h.client.GetJob(ctx, jobID)
		if err != nil {
			return nil, nil, fmt.Errorf("poll job %s: %w", jobID, err)
		}

		if progressToken != nil && session != nil {
			_ = session.NotifyProgress(ctx, &mcpsdk.ProgressNotificationParams{
				ProgressToken: progressToken,
				Message:       progressMessage(jobID, job),
				Progress:      float64(attempt),
			})
		}

		if isTerminal(job.Status) || time.Now().After(deadline) {
			res := &runResult{
				JobID:    jobID,
				Status:   string(job.Status),
				ExitCode: job.ExitCode,
				Node:     job.Node,
			}
			if job.StartedAt != nil {
				end := time.Now()
				if job.FinishedAt != nil {
					end = *job.FinishedAt
				}
				res.DurationSeconds = end.Sub(*job.StartedAt).Seconds()
			}
			if !isTerminal(job.Status) {
				res.TimedOutWaiting = true
			}
			res.PendingReason = job.PendingReason
			if job.QueuedUntil != nil && job.Status == dispatch.StatusPending {
				res.QueuedUntil = job.QueuedUntil.Format(time.RFC3339)
			}
			if rc, lerr := h.client.JobLogs(ctx, jobID, false); lerr == nil {
				data, _ := io.ReadAll(rc)
				rc.Close()
				res.LogTail = tail(string(data), tailLines)
			}
			return nil, res, nil
		}

		select {
		case <-ctx.Done():
			return nil, nil, fmt.Errorf("wait for job %s: %w", jobID, ctx.Err())
		case <-time.After(pollInterval):
		}
		elapsed += pollInterval.Seconds()
		_ = elapsed
	}
}

// progressMessage is the progress line for a polled job: its status, plus why it is still
// pending when grove says so (queued behind a snooze, waiting for a free worker).
func progressMessage(jobID string, job *dispatch.Job) string {
	msg := fmt.Sprintf("job %s: %s", jobID, job.Status)
	if job.Status == dispatch.StatusPending && job.PendingReason != "" {
		msg += " (" + job.PendingReason + ")"
	}
	return msg
}

func isTerminal(s dispatch.Status) bool {
	switch s {
	case dispatch.StatusSuccess, dispatch.StatusFailed, dispatch.StatusCanceled, dispatch.StatusLost:
		return true
	default:
		return false
	}
}

// tail returns the last n lines of s.
func tail(s string, n int) string {
	if n <= 0 {
		return ""
	}
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(lines) <= n {
		return strings.Join(lines, "\n")
	}
	return strings.Join(lines[len(lines)-n:], "\n")
}

// --- grove_job_status ------------------------------------------------------------------------

type jobIDArgs struct {
	JobID string `json:"job_id" jsonschema:"the job id returned by grove_run or grove_fleet"`
}

func (h *handlers) jobStatus(ctx context.Context, _ *mcpsdk.CallToolRequest, args jobIDArgs) (*mcpsdk.CallToolResult, *dispatch.Job, error) {
	if strings.TrimSpace(args.JobID) == "" {
		return nil, nil, errors.New("job_id is required")
	}
	job, err := h.client.GetJob(ctx, args.JobID)
	if err != nil {
		return nil, nil, err
	}
	return nil, job, nil
}

// --- grove_job_logs --------------------------------------------------------------------------

type jobLogsArgs struct {
	JobID     string `json:"job_id" jsonschema:"the job id to fetch logs for"`
	TailLines int    `json:"tail_lines,omitempty" jsonschema:"trailing log lines to return; default 200"`
}

type jobLogsResult struct {
	JobID   string `json:"job_id"`
	LogTail string `json:"log_tail"`
}

func (h *handlers) jobLogs(ctx context.Context, _ *mcpsdk.CallToolRequest, args jobLogsArgs) (*mcpsdk.CallToolResult, *jobLogsResult, error) {
	if strings.TrimSpace(args.JobID) == "" {
		return nil, nil, errors.New("job_id is required")
	}
	tailLines := args.TailLines
	if tailLines <= 0 {
		tailLines = 200
	}
	rc, err := h.client.JobLogs(ctx, args.JobID, false)
	if err != nil {
		return nil, nil, err
	}
	data, err := io.ReadAll(rc)
	rc.Close()
	if err != nil {
		return nil, nil, fmt.Errorf("read job logs: %w", err)
	}
	return nil, &jobLogsResult{JobID: args.JobID, LogTail: tail(string(data), tailLines)}, nil
}

// --- grove_job_cancel ------------------------------------------------------------------------

type jobCancelResult struct {
	JobID     string `json:"job_id"`
	Cancelled bool   `json:"cancelled"`
}

func (h *handlers) jobCancel(ctx context.Context, _ *mcpsdk.CallToolRequest, args jobIDArgs) (*mcpsdk.CallToolResult, *jobCancelResult, error) {
	if strings.TrimSpace(args.JobID) == "" {
		return nil, nil, errors.New("job_id is required")
	}
	if err := h.client.CancelJob(ctx, args.JobID); err != nil {
		return nil, nil, err
	}
	return nil, &jobCancelResult{JobID: args.JobID, Cancelled: true}, nil
}

// --- grove_recycle_vm ------------------------------------------------------------------------

type nameArgs struct {
	Name string `json:"name" jsonschema:"the VM name, as returned by grove_fleet"`
}

type recycleResult struct {
	Name     string `json:"name"`
	Recycled bool   `json:"recycled"`
}

func (h *handlers) recycleVM(ctx context.Context, _ *mcpsdk.CallToolRequest, args nameArgs) (*mcpsdk.CallToolResult, *recycleResult, error) {
	if strings.TrimSpace(args.Name) == "" {
		return nil, nil, errors.New("name is required")
	}
	drainStarted, err := h.client.RecycleVM(ctx, args.Name)
	if err != nil {
		return nil, nil, err
	}
	return nil, &recycleResult{Name: args.Name, Recycled: drainStarted}, nil
}

// --- grove_pause_worker ----------------------------------------------------------------------

type pauseWorkerArgs struct {
	Name   string `json:"name" jsonschema:"the worker (Mac) name, as returned by grove_fleet"`
	Paused bool   `json:"paused" jsonschema:"true to cordon (pause scheduling), false to resume"`
}

type pauseWorkerResult struct {
	Name   string `json:"name"`
	Paused bool   `json:"paused"`
}

func (h *handlers) pauseWorker(ctx context.Context, _ *mcpsdk.CallToolRequest, args pauseWorkerArgs) (*mcpsdk.CallToolResult, *pauseWorkerResult, error) {
	if strings.TrimSpace(args.Name) == "" {
		return nil, nil, errors.New("name is required")
	}
	var err error
	if args.Paused {
		err = h.client.PauseWorker(ctx, args.Name)
	} else {
		err = h.client.ResumeWorker(ctx, args.Name)
	}
	if err != nil {
		return nil, nil, err
	}
	return nil, &pauseWorkerResult{Name: args.Name, Paused: args.Paused}, nil
}

// --- grove_snooze_worker / grove_wake_worker ----------------------------------------------

type snoozeWorkerArgs struct {
	Name  string `json:"name,omitempty" jsonschema:"the worker (Mac) to snooze; omit for this Mac's own worker"`
	For   string `json:"for,omitempty" jsonschema:"how long, e.g. 90m or 2h (default 2h, max 24h)"`
	Until string `json:"until,omitempty" jsonschema:"snooze until this RFC 3339 time instead of for a duration"`
	Now   bool   `json:"now,omitempty" jsonschema:"also requeue running build/shell jobs on other workers; agent jobs are left running"`
}

func (h *handlers) snoozeWorker(ctx context.Context, _ *mcpsdk.CallToolRequest, args snoozeWorkerArgs) (*mcpsdk.CallToolResult, *server.SnoozeResponse, error) {
	name := strings.TrimSpace(args.Name)
	if name == "" {
		var err error
		if name, err = h.ownWorker(ctx); err != nil {
			return nil, nil, err
		}
	}
	res, err := h.client.SnoozeWorker(ctx, name, server.SnoozeRequest{For: args.For, Until: args.Until, Now: args.Now})
	if err != nil {
		return nil, nil, err
	}
	return nil, res, nil
}

type wakeWorkerArgs struct {
	Name string `json:"name,omitempty" jsonschema:"the worker to wake; omit for this Mac's own worker"`
}

func (h *handlers) wakeWorker(ctx context.Context, _ *mcpsdk.CallToolRequest, args wakeWorkerArgs) (*mcpsdk.CallToolResult, *server.WakeResponse, error) {
	name := strings.TrimSpace(args.Name)
	if name == "" {
		var err error
		if name, err = h.ownWorker(ctx); err != nil {
			return nil, nil, err
		}
	}
	res, err := h.client.WakeWorker(ctx, name)
	if err != nil {
		return nil, nil, err
	}
	return nil, res, nil
}

// ownWorker is the worker this credential may snooze, when it holds exactly one
// worker:snooze:<name> scope.
func (h *handlers) ownWorker(ctx context.Context) (string, error) {
	p, err := h.client.WhoAmI(ctx)
	if err != nil {
		return "", err
	}
	var names []string
	for _, s := range p.Scopes {
		if w, ok := strings.CutPrefix(s, server.ScopeSnoozePrefix); ok {
			names = append(names, w)
		}
	}
	if len(names) != 1 {
		return "", errors.New("name is required: this credential does not name exactly one worker it may snooze")
	}
	return names[0], nil
}

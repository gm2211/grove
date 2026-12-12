// Package mcp implements grove's Model Context Protocol server: the fleet and job-dispatch API
// exposed as MCP tools/resources/prompts over stdio, so Claude Code, Codex and Claude Desktop can
// drive the grove fleet directly. See docs/MCP.md for client setup and ARCHITECTURE.md for the
// underlying HTTP API this talks to.
package mcp

import (
	"context"
	"errors"
	"strings"

	"github.com/gm2211/grove/internal/apiclient"
	"github.com/gm2211/grove/internal/config"
	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

const serverInstructions = `grove exposes a private fleet of build/agent machines (Macs + Linux) reachable only over
your tailnet. Use grove_fleet to see what's available (pools, online/cordoned workers, VM and
node counts) before submitting work. Use grove_run to submit a build or agent job to a pool;
raw shell requires control-plane operator scope. By default it waits for completion and returns exit
code and a log tail. Use grove_job_status / grove_job_logs / grove_job_cancel to manage jobs
submitted with wait=false or by other clients. grove_recycle_vm and grove_pause_worker are
fleet-maintenance actions — use them deliberately, they affect real machines.

A snoozed worker belongs to its owner, who is using that machine: do not wake it (grove_wake_worker)
to get your job to run, and do not treat it as broken. Jobs for a pool wait in the pool's queue and
take whichever worker frees up first; if every worker that could run a job is snoozed the job stays
pending with a pending_reason and a queued_until time, and resumes by itself when the snooze ends.

For GPU work (training, inference), call grove_compute to see each GPU's backend (cuda on NVIDIA,
metal on Apple silicon) and usable memory, then grove_run with gpu, gpu_memory_gib and gpu_prefer
(fast or big). Leave pool empty: grove picks the GPU. A job without gpu never runs on one.`

// NewServer builds the grove MCP server, wired against the grove HTTP API at cfg.Server.URL
// (Authorization: Bearer cfg.Server.Token). version is reported to clients as the server's
// implementation version (e.g. the grove CLI version).
func NewServer(cfg *config.Config, version string) (*mcpsdk.Server, error) {
	baseURL := strings.TrimSpace(cfg.Server.URL)
	if baseURL == "" {
		return nil, errors.New("grove server URL is not configured — set server.url in ~/.config/grove/config.yaml (or $GROVE_CONFIG)")
	}
	token, err := config.ResolveServerToken(context.Background(), cfg)
	if err != nil {
		return nil, err
	}
	client := apiclient.New(baseURL, token)
	return newServerWithClient(client, version), nil
}

func newServerWithClient(client *apiclient.Client, version string) *mcpsdk.Server {
	h := &handlers{client: client}

	impl := &mcpsdk.Implementation{
		Name:    "grove",
		Title:   "grove fleet",
		Version: version,
	}
	s := mcpsdk.NewServer(impl, &mcpsdk.ServerOptions{
		Instructions: serverInstructions,
	})

	mcpsdk.AddTool(s, &mcpsdk.Tool{
		Name:        "grove_fleet",
		Description: "Get a normalised summary of the grove fleet: hosts, workers online/cordoned, VMs by pool/status, nodes ready, and running job count. Call this before submitting work to see what pools and capacity exist.",
	}, h.fleet)

	mcpsdk.AddTool(s, &mcpsdk.Tool{
		Name: "grove_compute",
		Description: "List the fleet's GPUs: for each GPU pool and worker, the backend (cuda or metal), model, memory " +
			"(unified on Apple silicon), the memory a job can actually use there (usableMemoryMiB), whether the worker is " +
			"online, and each GPU pool's running/waiting jobs. Call it before grove_run with gpu, to pick backend, " +
			"gpu_memory_gib and gpu_prefer that fit.",
	}, h.compute)

	mcpsdk.AddTool(s, &mcpsdk.Tool{
		Name: "grove_run",
		Description: "Submit a job to the grove fleet: run a build (clone repo@ref then run script), an agent session, or a raw shell command (needs an operator or dispatch:shell credential). " +
			"or a long-lived agent session on a given pool. By default (wait=true) this blocks until the job reaches " +
			"a terminal state and returns its exit code, node, duration, and a log tail; pass wait=false to submit " +
			"and return immediately with just the job id (useful for long-running agent sessions — poll with " +
			"grove_job_status / grove_job_logs afterwards).",
	}, h.run)

	mcpsdk.AddTool(s, &mcpsdk.Tool{
		Name:        "grove_job_status",
		Description: "Get the current status of a previously submitted job (pending/running/success/failed/canceled/lost), including exit code, node, and timestamps.",
	}, h.jobStatus)

	mcpsdk.AddTool(s, &mcpsdk.Tool{
		Name:        "grove_job_logs",
		Description: "Fetch the trailing log lines for a job.",
	}, h.jobLogs)

	mcpsdk.AddTool(s, &mcpsdk.Tool{
		Name:        "grove_job_cancel",
		Description: "Cancel a running or pending job.",
	}, h.jobCancel)

	mcpsdk.AddTool(s, &mcpsdk.Tool{
		Name:        "grove_recycle_vm",
		Description: "Recycle (drain then delete) a VM by name; the fleet reconciler recreates it from its image. Use when a VM is wedged or needs a clean image pull. This disrupts any job currently running on it.",
	}, h.recycleVM)

	mcpsdk.AddTool(s, &mcpsdk.Tool{
		Name:        "grove_pause_worker",
		Description: "Cordon (paused=true) or resume (paused=false) scheduling on a worker Mac. Cordoning stops new VMs/jobs from landing there without disturbing what's already running.",
	}, h.pauseWorker)

	mcpsdk.AddTool(s, &mcpsdk.Tool{
		Name:        "grove_snooze_worker",
		Description: "Snooze a worker Mac for a while so its owner can use it: no new work, VMs drain, and it resumes by itself (default 2h, max 24h). Omit name for this Mac's own worker. With now=true, build/shell jobs running there are requeued on other workers; agent jobs keep running. Only snooze the owner's own Mac.",
	}, h.snoozeWorker)

	mcpsdk.AddTool(s, &mcpsdk.Tool{
		Name:        "grove_wake_worker",
		Description: "End a worker's snooze now. Only do this when the worker's owner asked; a snoozed worker is not available to jobs. It stays paused if an operator or health pause also holds it.",
	}, h.wakeWorker)

	s.AddResource(&mcpsdk.Resource{
		URI:         fleetResourceURI,
		Name:        "grove-fleet",
		Description: "Normalised fleet summary as JSON (same shape as the grove_fleet tool result).",
		MIMEType:    "application/json",
	}, h.readFleetResource)

	s.AddResource(&mcpsdk.Resource{
		URI:         jobsResourceURI,
		Name:        "grove-jobs-recent",
		Description: "The most recent jobs (up to 50), newest first, as JSON.",
		MIMEType:    "application/json",
	}, h.readRecentJobsResource)

	s.AddPrompt(ciPrompt(), h.getCIPrompt)

	return s
}

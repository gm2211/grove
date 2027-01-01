// Package dispatch turns a self-contained JobRequest into a parameterized Nomad job and tracks it.
package dispatch

import (
	"context"
	"io"
	"time"

	"github.com/gm2211/grove/internal/broker"
	"github.com/gm2211/grove/internal/compute"
	"github.com/gm2211/grove/internal/grant"
)

// Kind selects which parameterized Nomad job a request maps to.
type Kind string

const (
	// KindBuild clones repo@ref, runs Script, uploads ./artifacts/** to the artifact store.
	KindBuild Kind = "build"
	// KindAgent runs a long-lived coding-agent session (Claude Code / Codex) against a checkout.
	KindAgent Kind = "agent"
	// KindShell runs an arbitrary command; used by `grove exec` and the MCP grove_run tool.
	KindShell Kind = "shell"
)

// JobRequest is everything needed to run a unit of work somewhere in the fleet.
type JobRequest struct {
	Kind Kind `json:"kind"`
	// Pool is the fleet.yaml pool the job runs in. Leave it empty: Submit then places the job from
	// what it asks for (placePool: a shared macOS pool first, a shared Linux pool for a job whose
	// environment is an image with no toolchain), and the job's record carries the pool chosen. Name
	// one only for a sealed pool, which is a decision about trust that a description doesn't carry.
	Pool string `json:"pool"`
	Repo string `json:"repo,omitempty"` // git URL
	Ref  string `json:"ref,omitempty"`  // commit SHA, branch or tag
	// Script is run with bash -eo pipefail in the checkout (build/agent) or cwd (shell).
	Script string `json:"script"`
	// Env is injected as environment variables. Credentials belong in Secrets instead.
	Env map[string]string `json:"env,omitempty"`
	// Secrets names operator-set secrets (internal/secrets) the job needs. Each is resolved on
	// the control plane at dispatch and exported under its own name; the submitter never sends
	// or sees the value, and the job record keeps only the names.
	Secrets []string `json:"secrets,omitempty"`
	// Credentials are real tokens the submitter hands grove for this job, which the job itself
	// never sees: it gets a placeholder under each Env, and the credential broker on its worker
	// swaps the token in on the way to the token's service (see internal/broker). Only shared
	// pools can use them; the job record keeps Kind and Env, never Token.
	Credentials []Credential `json:"credentials,omitempty"`
	// Timeout is a duration string ("30m", "2h", "90s") or a JSON number of SECONDS on the wire —
	// never raw nanoseconds. See Duration's doc comment.
	Timeout Duration `json:"timeout,omitempty"`
	// Meta is free-form and round-tripped (an orchestrator can put its own task ids here).
	Meta map[string]string `json:"meta,omitempty"`
	// Requester is an opaque label for who submitted (orchestrator, mcp:claude-code, cli).
	Requester string `json:"requester,omitempty"`
	// SubmittedBy is set by Grove from the authenticated device identity. Client input is ignored.
	// It lets a dispatcher cancel its own jobs without granting fleet-wide operator power.
	SubmittedBy string `json:"submittedBy,omitempty"`
	// Caller is the authenticated principal behind this submission, set by the API
	// (internal/server) and never read from or written to JSON. Submit hands it to RepoAuth, which
	// decides whether this submitter's job may clone with the armed private-repo credential. The
	// zero value is nobody: a Submit that doesn't say who is asking gets no token. It is not kept
	// on the job record; a redispatch reuses the payload the first dispatch was given.
	Caller grant.Caller `json:"-"`
	// IdempotencyKey, if set, makes a repeat Submit with the same key return the existing Job
	// instead of dispatching again. Scoped to SubmittedBy: only the same caller's earlier job is
	// replayed. Orchestrator convention: "<orchestrator>:<taskId>:<runId>".
	IdempotencyKey string `json:"idempotencyKey,omitempty"`
	// Resources optionally hints at this job's desired sizing. Nomad cannot resize a parameterized
	// job's `resources` block per dispatch (there is no dispatch-time equivalent of job update), so
	// this is *not* applied to the running job yet — it is only validated against the target pool's
	// configured job defaults (fleet.yaml pool.jobCPU/jobMemory, see PoolConfig) and Submit rejects
	// a request that exceeds them with a 400. See docs/JOBS.md "Per-job resource sizing" for the
	// full limitation and the plan for real per-dispatch sizing.
	Resources *ResourceHint `json:"resources,omitempty"`
	// RetryLost says whether a job is rerun in another VM when its VM dies under it
	// (up to MaxAttempts runs, and never again once it was lost on QuarantineMachines different
	// machines). Nil means the default: build and shell jobs are rerun, agent jobs are not, since
	// an agent may already have pushed or posted something a rerun would do twice.
	RetryLost *bool `json:"retryLost,omitempty"`
	// PinPool keeps the job in Pool even when it can't be placed there: no fallback to another
	// pool (see PoolConfig.Fallback). For a job that needs the pool's OS, e.g. one that runs
	// docker or apt-get.
	PinPool bool `json:"pinPool,omitempty"`
	// Xcode asks for a macOS VM that has the Mac's Xcode shared into it (fleet.yaml hostXcode):
	// the job is dispatched to an Xcode variant of the pool's job, which only places on VMs whose
	// Nomad meta says xcode = "true". Macs with no Xcode still run the pool's other jobs. Only for
	// a shared macOS pool whose fleet.yaml has hostXcode; Submit refuses it anywhere else with a
	// 400, and an Xcode job stays in its pool (like PinPool). See docs/JOBS.md "Jobs that need Xcode".
	Xcode bool `json:"xcode,omitempty"`
	// GPU asks for a GPU: which backend (cuda, metal, any), how much GPU memory at least, and
	// whether to prefer the fastest or the biggest one that fits. Submit places the job in the GPU
	// pool whose worker ranks first (compute.Rank over Options.Compute's offers), or refuses it
	// with a 400 that names the largest GPU there is. A GPU job stays in its pool (like PinPool),
	// and a job without GPU is never placed in a GPU pool automatically. See docs/GPU.md.
	GPU *compute.Request `json:"gpu,omitempty"`
	// Environment asks for the image the job's script runs in (kind build only, for now). The
	// control plane decides: the image must be pinned by digest and allowed by the pool's
	// fleet.yaml `environments.allow`, or Submit refuses with a 400. A job with an environment
	// stays in its pool (macOS has no containers) unless it carries a Toolchain, in which case it
	// may fall back to a macOS pool that has toolchains enabled. See docs/JOBS.md "Job
	// environments".
	Environment *Environment `json:"environment,omitempty"`
	// Private makes this a private job (docs/PRIVATE-JOBS.md): the pool's model answers
	// Private.Input, a sealed frame only the caller and the job's offline VM can open. Submit
	// refuses every other field grove would keep in the clear, and the record keeps only the
	// model and ticket.
	Private *Private `json:"private,omitempty"`
}

// Environment is JobRequest.Environment.
type Environment struct {
	// Image is "<registry>/<repository>@sha256:<64 hex>": explicit registry host, digest, no tag.
	Image string `json:"image"`
	// Toolchain asks for native tool versions instead of (on a macOS pool) or as well as (on a
	// Linux pool) the image. The control
	// plane validates it (ValidateToolchain) and hands the worker only the re-marshalled form.
	Toolchain *Toolchain `json:"toolchain,omitempty"`
}

// Credential is one JobRequest.Credentials entry.
type Credential struct {
	// Kind is the service the token is for; it fixes the hosts the broker sends it to.
	Kind broker.Kind `json:"kind"`
	// Env is the variable the job finds the placeholder in, e.g. GH_TOKEN or
	// CLAUDE_CODE_OAUTH_TOKEN.
	Env string `json:"env"`
	// Token is the real credential. It is accepted on submit and on UpdateCredentials and never
	// stored or returned.
	Token string `json:"token,omitempty"`
}

// MaxCredentials caps JobRequest.Credentials.
const MaxCredentials = 8

// retryLost is req's effective RetryLost.
func (req JobRequest) retryLost() bool {
	if req.RetryLost != nil {
		return *req.RetryLost
	}
	return req.Kind != KindAgent
}

// ResourceHint is JobRequest.Resources: a CPU/memory sizing hint, in the same units as
// PoolConfig/fleet.Pool's job defaults (MHz / MiB).
type ResourceHint struct {
	CPU    int `json:"cpu,omitempty"`    // MHz
	Memory int `json:"memory,omitempty"` // MiB
}

// Status of a Job.
type Status string

const (
	StatusPending  Status = "pending"
	StatusRunning  Status = "running"
	StatusSuccess  Status = "success"
	StatusFailed   Status = "failed"
	StatusCanceled Status = "canceled"
	StatusLost     Status = "lost"
)

// Job is a submitted request plus what happened to it.
type Job struct {
	ID          string     `json:"id"` // dispatched Nomad job id
	Request     JobRequest `json:"request"`
	Status      Status     `json:"status"`
	AllocID     string     `json:"allocId,omitempty"`
	Node        string     `json:"node,omitempty"`
	ExitCode    *int       `json:"exitCode,omitempty"`
	SubmittedAt time.Time  `json:"submittedAt"`
	StartedAt   *time.Time `json:"startedAt,omitempty"`
	FinishedAt  *time.Time `json:"finishedAt,omitempty"`
	Artifacts   []Artifact `json:"artifacts,omitempty"`
	// ArtifactsError says why grove could not copy back what this ended shared-pool job left in
	// ./artifacts, or could not tell whether it left anything. Empty when the copy worked, also for a
	// job that left nothing: without it a caller can't tell lost work from no work.
	ArtifactsError string `json:"artifactsError,omitempty"`
	// ArtifactsExpiredAt is when grove deleted this job's artifacts under its retention policy
	// (see config.ArtifactRetention); Artifacts is empty from then on.
	ArtifactsExpiredAt *time.Time        `json:"artifactsExpiredAt,omitempty"`
	Meta               map[string]string `json:"meta,omitempty"`
	// TimedOut is true when the job's script was killed by run.sh's own `timeout` wrapper (exit code
	// 124 is the POSIX `timeout(1)` convention for "killed for exceeding the deadline" — see
	// nomad/jobs/*.nomad.hcl's run.sh).
	TimedOut bool `json:"timedOut,omitempty"`
	// Signal is a human name ("SIGTERM", "SIGKILL", …) for the Unix signal (if any) that ended the
	// task, nil otherwise.
	Signal *string `json:"signal,omitempty"`
	// FailureReason is set for lost/infra faults (Nomad DriverError/SetupError/DownloadError, or a
	// generic "node lost" message for a StatusLost job) so callers can classify it as transient/retryable
	// rather than a genuine script failure.
	FailureReason *string    `json:"failureReason,omitempty"`
	Placement     *Placement `json:"placement,omitempty"`
	// Attempts lists where the job ran, one entry per run: a job whose VM died under it is rerun
	// in another (see JobRequest.RetryLost). A sealed pool's driver records every run; a shared
	// pool's job gets an entry per lost or finished allocation (reschedule.go).
	Attempts []Attempt `json:"attempts,omitempty"`
	// Quarantined is set on a failed job that grove stopped running because it was lost on
	// QuarantineMachines different machines: the job itself most likely takes them down, so it
	// must not simply be resubmitted. FailureReason says where it was lost.
	Quarantined bool `json:"quarantined,omitempty"`
	// RepoCredentialUsed records that this job's clone was given the control plane's armed
	// private-repo credential (see internal/gitauth and Options.RepoAuth). The credential itself
	// is never stored on the Job or returned by the API — this is only the audit bit saying one
	// was in play.
	RepoCredentialUsed bool `json:"repoCredentialUsed,omitempty"`
	// Untrusted records that the job ran in a cloud node pool (PoolConfig.Untrusted): on a
	// machine grove trusts with nothing, whose owner could read or change what it did. Its result,
	// logs and artifacts are only as good as that machine.
	Untrusted bool `json:"untrusted,omitempty"`
	// PendingReason explains why a StatusPending job hasn't been placed yet, derived from Nomad's
	// blocked-evaluation metrics (constraint filtered / dimension exhausted / class filtered / no
	// nodes available — see nomad.Client.JobEvaluations). Empty when the job isn't pending, or
	// Nomad hasn't recorded a placement failure (yet).
	PendingReason string `json:"pendingReason,omitempty"`
	// Fallback is set when the job ran in another pool than Request.Pool because nothing there
	// could place it (see PoolConfig.Fallback).
	Fallback *Fallback `json:"fallback,omitempty"`
	// QueuedUntil is set on a pending job while a snoozed worker of its pool is the reason it is
	// waiting (see PoolWaiter): the end of the latest relevant snooze. The job is queued, not
	// failing; its pending timeout starts counting from here.
	QueuedUntil *time.Time `json:"queuedUntil,omitempty"`
	// Evictions lists the times grove moved this job off a snoozed worker (`snooze --now`) and
	// requeued it on its pool. The job carries no pin to the old worker: whichever worker of the
	// pool frees up first takes it.
	Evictions []Eviction `json:"evictions,omitempty"`
}

// Eviction records one requeue of a job off a snoozed worker.
type Eviction struct {
	Worker string    `json:"worker"`
	At     time.Time `json:"at"`
	Reason string    `json:"reason"`
}

// Placement is where a job's allocation landed, resolved via the Nomad node's meta (see
// internal/fleet/scripts.go's nomadMetaScript, which writes meta.pool/meta.host/meta.vm).
type Placement struct {
	AllocID  string `json:"allocId,omitempty"`
	NodeID   string `json:"nodeId,omitempty"`
	VMID     string `json:"vmId,omitempty"`
	WorkerID string `json:"workerId,omitempty"`
}

// Artifact is a file a job produced, stored in the control plane's artifact store.
type Artifact struct {
	Path        string `json:"path"`
	URL         string `json:"url"`
	Size        int64  `json:"size"`
	ContentType string `json:"contentType,omitempty"`
}

// LogLine is one stream-tagged line of job output.
type LogLine struct {
	Stream string    // "stdout" | "stderr"
	Line   string    // one line, no trailing newline
	Time   time.Time // when this line was read from Nomad — best-effort, not the guest's own timestamp
}

// RepoAuth resolves the credential a job's `git clone` should use, if the control plane has one
// armed for that repository. It is the seam internal/gitauth's Store satisfies; a nil RepoAuth
// (the default) means grove never supplies clone credentials and only public repositories can be
// sourced.
type RepoAuth interface {
	// TokenFor returns the clone token for repoURL in a job submitted by caller, and ok=false when
	// private-repo sourcing is off, repoURL is out of the armed credential's scope, or caller may
	// not trigger a private clone. The implementation decides who may; dispatch only passes on
	// who is asking, and there is no way to ask without saying.
	TokenFor(repoURL string, caller grant.Caller) (token string, ok bool)
}

// ImageResolver pins an image tag to a digest at submit time. internal/registryauth's Resolver
// implements it with an authenticated registry request.
type ImageResolver interface {
	// ResolveTag takes "<registry>/<repository>:<tag>" and returns
	// "<registry>/<repository>@sha256:<64 hex>", or an error. A failure is never papered over
	// with the tag.
	ResolveTag(ctx context.Context, ref string) (pinned string, err error)
}

// SecretResolver turns named secrets into their values at dispatch time (internal/secrets.Store).
type SecretResolver interface {
	Resolve(names []string) (map[string]string, error)
}

// Service is the seam used by the HTTP server, the CLI and the MCP server.
type Service interface {
	// Submit dispatches req and returns the resulting Job. created is false when req.IdempotencyKey
	// matched an existing job — in that case the existing Job is returned unchanged and nothing is
	// (re-)dispatched.
	Submit(ctx context.Context, req JobRequest) (job *Job, created bool, err error)
	Get(ctx context.Context, id string) (*Job, error)
	List(ctx context.Context) ([]Job, error)
	// Logs streams combined stdout+stderr; follow keeps the stream open until the job ends.
	//
	// A job that hasn't been allocated yet (still StatusPending, no Nomad allocation) is not an
	// error by itself: with follow=true, Logs polls for an allocation (roughly once a second) until
	// one appears, the job reaches a terminal status, or ctx is done (the caller — the HTTP handler
	// — bounds this with a deadline; see server docs), then streams normally. With follow=false, a
	// missing allocation is reported as ErrNoAllocationYet without waiting — the caller (the HTTP
	// handler) turns that into a 200 with an empty body rather than an error, since "no output yet"
	// is a legitimate state for a pending job, not a failure.
	Logs(ctx context.Context, id string, follow bool) (io.ReadCloser, error)
	// LogLines streams stdout/stderr as discrete, stream-tagged lines (used for the NDJSON log mode;
	// the plain/SSE modes keep using Logs). The channel is closed when both streams are drained (or,
	// with follow, when ctx is done or the job reaches a terminal status). Line ORDER across the two
	// streams is best-effort (same non-determinism the existing byte-level Logs merge already has —
	// see mergedLogReader) since stdout/stderr are two independent goroutines racing to send. See
	// Logs for the no-allocation-yet / ErrNoAllocationYet semantics, which apply identically here.
	LogLines(ctx context.Context, id string, follow bool) (<-chan LogLine, error)
	Cancel(ctx context.Context, id string) error
	// RunReconciler reconciles every non-terminal job's status against Nomad on each tick of
	// interval (and once immediately), until ctx is done. It exists so a job's status — in
	// particular lost-detection for an orphaned or stuck-pending job — advances even when nothing
	// is actively calling Get/List for it (see Options.PendingTimeout). `grove serve` runs this in
	// the background; a failed reconcile for one job is logged and doesn't stop the sweep. Returns
	// ctx.Err() once ctx is done.
	RunReconciler(ctx context.Context, interval time.Duration) error
	// UpdateCredentials replaces the tokens behind a live job's credentials, matched by Env: a
	// submitter refreshing a token, or sending its tokens again after a control-plane restart.
	// The job's placeholders don't change. ErrNotFound for an unknown job, ErrJobEnded for one
	// that has ended.
	UpdateCredentials(ctx context.Context, id string, creds []Credential) error
	// BrokerEntries returns the credential-broker entries of every live job placed on worker, each
	// with a fresh lease, and forgets those of jobs that have ended.
	BrokerEntries(ctx context.Context, worker string) ([]broker.Entry, error)
}

package dispatch

import (
	"bufio"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/gm2211/grove/internal/privatejob"
	"io"
	"log/slog"
	"net/url"
	"os"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"context"

	"github.com/gm2211/grove/internal/artifacts"
	"github.com/gm2211/grove/internal/broker"
	"github.com/gm2211/grove/internal/compute"
	"github.com/gm2211/grove/internal/config"
	"github.com/gm2211/grove/internal/grant"
	"github.com/gm2211/grove/internal/nomad"
)

// ErrNotFound is returned by Get/Cancel/Logs when no job with the given id is known.
var ErrNotFound = errors.New("dispatch: job not found")

// ErrNoAllocationYet is returned by Logs/LogLines when a job has no Nomad allocation to stream
// from: with follow=false this is returned immediately (no wait); with follow=true it is only
// returned once allocIDFor has polled until ctx is done (deadline or cancellation) or the job
// reached a terminal status without ever getting an allocation. The HTTP server handler treats
// this as "200, empty body, X-Grove-Job-Status: pending" rather than an error response — see
// internal/server/handlers_jobs.go.
var ErrNoAllocationYet = errors.New("dispatch: job has no allocation yet")

// ErrLogsGone is returned by Logs and LogLines for a job whose log Nomad deleted with its allocation,
// or whose VM Nomad can no longer reach.
var ErrLogsGone = errors.New("dispatch: this job's log is gone: Nomad deleted it, or the VM that ran it was replaced or is offline")

// defaultAllocationPollInterval is how often allocIDFor re-checks Nomad for a job's allocation
// while waiting on follow=true, absent an Options.AllocationPollInterval override.
const defaultAllocationPollInterval = 1 * time.Second

// defaultPendingTimeout is how long a job may sit StatusPending with no Nomad allocation before
// reconcile gives up on it and marks it StatusLost, absent an Options.PendingTimeout override —
// see markLost's "no allocation within" reason.
const defaultPendingTimeout = 30 * time.Minute

// defaultUnplaceableGrace is how long a job may sit pending, with its pool showing no eligible
// node, before reconcile asks Options.PoolHealth why and fails the job when the answer is a
// known fault (enrolment erroring, VMs boot-looping, no worker for the pool). Long enough for a
// pool's node to register after a restart; far shorter than defaultPendingTimeout.
const defaultUnplaceableGrace = 3 * time.Minute

// overloadWait is how long after its submission a job may keep waiting because workers of its pool are
// overloaded (a PoolWaiter reason with no end). Its pending timeout runs from there, or from the end
// of the overload when that comes first, so a job still always ends (L3).
const overloadWait = 2 * time.Hour

// PoolHealth says why a pool has no node that can take a job. *fleet.PoolHealth implements it.
type PoolHealth interface {
	// UnplaceableReason returns "" when nothing known stops the pool from getting a node.
	UnplaceableReason(pool string) string
}

// PoolWaiter is an optional extension of PoolHealth (`*fleet.PoolHealth` implements it): it says
// when a pool's jobs should wait because a worker of the pool is snoozed. The workers of a pool are
// fungible and the queue is per pool; the waiter never holds a job for one worker.
//
// reason is the PendingReason to show ("" when no snooze concerns the pool); until is the end of
// the latest snooze among the pool's workers; exclusive is true when no other worker could ever
// run the pool's jobs, so the job must be queued rather than failed as unplaceable. A
// until is zero when nobody knows the end: the workers are overloaded, see overloadWait. A
// non-exclusive wait only pushes the pending timeout past until: a busy pool may stay busy that
// long, and the task must not be lost to a snooze.
type PoolWaiter interface {
	WaitReason(pool string, now time.Time) (reason string, until time.Time, exclusive bool)
}

// DefaultReconcileInterval is the tick interval `grove serve` passes to RunReconciler.
const DefaultReconcileInterval = 30 * time.Second

// defaultLogTerminalPollInterval is how often a follow=true Logs/LogLines stream re-checks
// whether the job it's following has gone terminal while already streaming, absent an
// Options.LogTerminalPollInterval override. See watchForTerminal.
const defaultLogTerminalPollInterval = 1 * time.Second

// defaultLogStreamGracePeriod is how long a follow=true Logs/LogLines stream stays open after
// observing its job go terminal, absent an Options.LogStreamGracePeriod override — long enough for
// Nomad to deliver whatever log frames it already had buffered before the stream is severed. See
// watchForTerminal.
const defaultLogStreamGracePeriod = 2 * time.Second

// Options configures a dispatch Service.
type Options struct {
	// PrivateKeys holds private jobs' keys and sealed inputs in memory (internal/privatejob). grove
	// serve builds one and hands the same pointer to the HTTP server, whose operator-only take
	// route is how a job's runner gets them, once. Nil: Submit refuses private jobs.
	PrivateKeys *privatejob.Keys
	// Deprecated: ArtifactsBase named the S3 bucket artifact paths were relative to, back when
	// artifacts lived in one. Nothing reads it; the store is the directory Artifacts is rooted at.
	ArtifactsBase string
	// Artifacts, when non-nil, is used to populate Job.Artifacts once a job reaches a terminal
	// status. Nil means "no artifact store configured" — Job.Artifacts is just never populated.
	Artifacts artifacts.Client
	// ArtifactRetention is how long a finished job's artifacts are kept (see
	// config.ArtifactRetention); zero values take the defaults. RunReconciler deletes them once
	// expired, when Artifacts also implements artifacts.Deleter.
	ArtifactRetention config.ArtifactRetention
	// StorePath overrides the on-disk job history location. Empty uses
	// $XDG_STATE_HOME/grove/jobs.json (default ~/.local/state/grove/jobs.json). Pass a path in a
	// throwaway directory (or leave the default empty-string sentinel via NewForTest) to disable
	// persistence, e.g. in tests.
	StorePath string
	// StatusTTL caps how often Get/List re-query Nomad for a job's allocations. Defaults to 3s.
	StatusTTL time.Duration
	// RepoAuth, when non-nil, is consulted at Submit time for a build/agent job's Repo: if the
	// control plane has a credential armed for it (see internal/gitauth), the token is handed to
	// the job's "source" prestart task, which clones the private repository before the caller's
	// script starts. Nil — the default — means no job ever gets clone credentials from grove.
	//
	// The token travels only in the dispatch payload (see encodePayload), which only the source
	// task receives: never env_json, so the caller's script never sees it, and never the stored
	// Job.Request, so it never lands in the on-disk job history nor in any API response;
	// Job.RepoCredentialUsed records that one was used.
	RepoAuth RepoAuth
	// ImageResolver, when non-nil, lets a job name its environment image by tag
	// ("<registry>/<repo>:<tag>", repository allowed by the pool's environments.allow): Submit
	// resolves the tag to a digest and pins it into the job, or refuses the submission. Nil means
	// tags are refused, as before.
	ImageResolver ImageResolver
	// AllowedImages, when non-nil, is a pool's fleet.yaml `environments.allow` as it is now, asked at
	// each Submit, so an edited list counts for the next job without a restart. false means it isn't
	// known, and the pool keeps the list grove started with (PoolConfig.AllowedImages).
	AllowedImages func(pool string) ([]string, bool)
	// Secrets resolves JobRequest.Secrets names to values at Submit time (internal/secrets.Store).
	// Each value is exported to the job under its name. It travels in the dispatch payload
	// (payload.go), never in env_json or any other dispatch meta, and is never stored on the Job
	// record. Who may name which secret is decided before Submit, by the API
	// (internal/server); nil means a request naming any secret is rejected.
	Secrets SecretResolver
	// AttemptsDir is where sealed pools' job drivers write each job's attempt record (see
	// AttemptRecord). Empty uses DefaultAttemptsDir.
	AttemptsDir string
	// Pools, when set, is used only to validate JobRequest.Resources hints against each pool's
	// configured job CPU/Memory defaults (Submit rejects a hint that exceeds them with a 400). It
	// is unrelated to EnsureJobs, which takes its own []PoolConfig directly — callers that already
	// have that slice (see internal/cli/serve.go) pass the same one here. Pool CPU/Memory here are
	// assumed already resolved to their effective (non-zero) value — see fleet.Pool.JobCPUOrDefault
	// /JobMemoryOrDefault — since a zero here is treated as "no configured limit for this pool" and
	// skips validation entirely, not as "0 MHz/MiB allowed".
	Pools []PoolConfig
	// AllocationPollInterval overrides defaultAllocationPollInterval — mainly for tests, so a
	// follow=true wait-for-allocation test isn't stuck sleeping in real seconds.
	AllocationPollInterval time.Duration
	// CredentialEntries holds live jobs' broker entries; nil: a registry of its own. `grove serve`
	// passes one so that an update can hand it to the next process.
	CredentialEntries *broker.Registry
	// PendingTimeout overrides defaultPendingTimeout: how long a job may sit StatusPending with no
	// Nomad allocation before reconcile marks it StatusLost (fleet full, or an unmatchable
	// placement constraint — Nomad will otherwise leave it queued forever).
	PendingTimeout time.Duration
	// PoolHealth, when set, lets reconcile fail a job fast (after UnplaceableGrace) when its pool
	// has no eligible node and the fleet knows why none will appear. Nil keeps only
	// PendingTimeout.
	PoolHealth PoolHealth
	// Compute lists where GPU jobs can run (fleet.Spec.ComputeOffers over Orchard's workers).
	// Submit ranks them to place a JobRequest.GPU job that names no pool. Nil places a GPU job in
	// the first GPU pool of its backend, with no memory check.
	Compute func(ctx context.Context) ([]compute.Offer, error)
	// UnplaceableGrace overrides defaultUnplaceableGrace.
	UnplaceableGrace time.Duration
	// FallbackAfter overrides defaultFallbackAfter and FallbackNoNodesAfter
	// defaultFallbackNoNodesAfter: how long an unplaced job waits before moving to its pool's
	// fallback pool, when its pool's nodes are busy / when its pool has no node at all.
	FallbackAfter        time.Duration
	FallbackNoNodesAfter time.Duration
	// LogTerminalPollInterval overrides defaultLogTerminalPollInterval — mainly for tests. See
	// watchForTerminal.
	LogTerminalPollInterval time.Duration
	// LogStreamGracePeriod overrides defaultLogStreamGracePeriod — mainly for tests. See
	// watchForTerminal.
	LogStreamGracePeriod time.Duration
	// UnknownGrace overrides DefaultUnknownGrace: how long a shared pool's allocation may stay
	// "unknown" (Nomad lost contact with its node) before grove treats it as lost.
	UnknownGrace time.Duration
}

type cachedStatus struct {
	at  time.Time
	job Job
}

type service struct {
	nomad     nomad.Client
	artifacts artifacts.Client
	opts      Options
	store     *store
	pools     map[string]PoolConfig
	// creds holds the real tokens behind jobs' credential placeholders, in memory only.
	creds *broker.Registry

	mu    sync.Mutex
	cache map[string]cachedStatus

	// jobLocks serialize everything that reads a job's record and writes it back (lockJob).
	jobLocksMu sync.Mutex
	jobLocks   map[string]*sync.Mutex
}

// lockJob takes job id's lock and returns its unlock. Every writer of a job's record (reconcile,
// Cancel, requeue through Evict, the tombstone sweep, artifact expiry) holds it from reading the
// record to its last write, and reads the record under it: without it, two callers (the sweep and
// an API Get, say) both acted on the same lost allocation and dispatched two reruns, or a reconcile
// that read the record before a Cancel wrote it back as running (spec S24, lifecycle.qnt).
// Keyed by anything a caller needs serialized; Submit uses it for an idempotency key.
func (s *service) lockJob(id string) func() {
	s.jobLocksMu.Lock()
	if s.jobLocks == nil {
		s.jobLocks = map[string]*sync.Mutex{}
	}
	m, ok := s.jobLocks[id]
	if !ok {
		m = &sync.Mutex{}
		s.jobLocks[id] = m
	}
	s.jobLocksMu.Unlock()
	m.Lock()
	return m.Unlock
}

// New builds a dispatch Service backed by nc. It opens (or creates) the on-disk job store.
func New(nc nomad.Client, opts Options) (Service, error) {
	if nc == nil {
		return nil, fmt.Errorf("dispatch: nomad client is required")
	}
	path := opts.StorePath
	if path == "" {
		path = defaultStorePath()
	}
	st, err := newStore(path)
	if err != nil {
		return nil, fmt.Errorf("dispatch: open store %s: %w", path, err)
	}
	if opts.StatusTTL <= 0 {
		opts.StatusTTL = 3 * time.Second
	}
	if opts.AllocationPollInterval <= 0 {
		opts.AllocationPollInterval = defaultAllocationPollInterval
	}
	if opts.UnplaceableGrace <= 0 {
		opts.UnplaceableGrace = defaultUnplaceableGrace
	}
	if opts.PendingTimeout <= 0 {
		opts.PendingTimeout = defaultPendingTimeout
	}
	if opts.FallbackAfter <= 0 {
		opts.FallbackAfter = defaultFallbackAfter
	}
	if opts.FallbackNoNodesAfter <= 0 {
		opts.FallbackNoNodesAfter = defaultFallbackNoNodesAfter
	}
	if opts.UnknownGrace <= 0 {
		opts.UnknownGrace = DefaultUnknownGrace
	}
	if opts.LogTerminalPollInterval <= 0 {
		opts.LogTerminalPollInterval = defaultLogTerminalPollInterval
	}
	opts.ArtifactRetention = opts.ArtifactRetention.WithDefaults()
	if opts.AttemptsDir == "" {
		opts.AttemptsDir = DefaultAttemptsDir()
	}
	if opts.LogStreamGracePeriod <= 0 {
		opts.LogStreamGracePeriod = defaultLogStreamGracePeriod
	}
	pools := make(map[string]PoolConfig, len(opts.Pools))
	for _, p := range opts.Pools {
		pools[p.Name] = p
	}
	creds := opts.CredentialEntries
	if creds == nil {
		creds = broker.NewRegistry(0)
	}
	return &service{nomad: nc, artifacts: opts.Artifacts, opts: opts, store: st, pools: pools, creds: creds, cache: map[string]cachedStatus{}}, nil
}

// jobName returns the parameterized Nomad job name for a kind×pool pair, e.g. "grove-build-linux".
func jobName(kind Kind, pool string) string {
	return fmt.Sprintf("grove-%s-%s", kind, pool)
}

// jobNameFor is the parameterized job req is dispatched to in pool: jobName, or for a job that
// needs Xcode its variant "grove-<kind>-<pool>-xcode", registered with a constraint on the Nomad
// meta xcode. Nomad fixes a parameterized job's constraints at registration, so the request picks
// a job rather than a dispatch-time constraint.
func jobNameFor(req JobRequest, pool string) string {
	if req.Xcode {
		return jobName(req.Kind, pool) + "-xcode"
	}
	return jobName(req.Kind, pool)
}

// envKeyPattern is what a JobRequest.Env key must look like: run.sh turns each one into a bash
// `export KEY=...`, so anything else would be shell syntax rather than a name.
var envKeyPattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

func validate(req JobRequest) error {
	switch req.Kind {
	case KindBuild, KindAgent, KindShell:
	case "":
		return fmt.Errorf("dispatch: kind is required")
	default:
		return fmt.Errorf("dispatch: unknown kind %q", req.Kind)
	}
	if req.Script == "" {
		return fmt.Errorf("dispatch: script is required")
	}
	if (req.Kind == KindBuild || req.Kind == KindAgent) && req.Repo == "" {
		return fmt.Errorf("dispatch: repo is required for kind %q", req.Kind)
	}
	if req.Repo != "" && !strings.HasPrefix(req.Repo, "https://") {
		return fmt.Errorf("dispatch: repo must be an https:// URL")
	}
	if strings.ContainsAny(req.Repo, "\n\r") || strings.ContainsAny(req.Ref, "\n\r") {
		return fmt.Errorf("dispatch: repo and ref must be a single line")
	}
	if strings.HasPrefix(req.Ref, "-") {
		return fmt.Errorf("dispatch: ref must not start with '-'")
	}
	if err := validateCredentials(req); err != nil {
		return err
	}
	if req.GPU != nil {
		if err := req.GPU.Validate(); err != nil {
			return fmt.Errorf("dispatch: %w", err)
		}
	}
	if req.Environment != nil && req.Kind != KindBuild {
		return fmt.Errorf("dispatch: environment is only supported for kind %q", KindBuild)
	}
	if req.Environment != nil {
		if err := ValidateToolchain(req.Environment.Toolchain); err != nil {
			return fmt.Errorf("dispatch: %w", err)
		}
	}
	seen := make(map[string]struct{}, len(req.Secrets))
	for _, name := range req.Secrets {
		if !envKeyPattern.MatchString(name) {
			return fmt.Errorf("dispatch: secret name %q is not a valid shell variable name", name)
		}
		if _, dup := seen[name]; dup {
			return fmt.Errorf("dispatch: secret %q is named twice", name)
		}
		seen[name] = struct{}{}
		// The secret is exported under its own name; an env entry of the same name would make
		// which value the job sees an accident of ordering.
		if _, clash := req.Env[name]; clash {
			return fmt.Errorf("dispatch: %q is both an env key and a named secret", name)
		}
	}
	// A shell job's payload is its script, unless it starts with a payload header (payload.go).
	if req.Kind == KindShell && strings.HasPrefix(req.Script, payloadPrefix) {
		return fmt.Errorf("dispatch: a shell script must not start with %q", payloadPrefix)
	}
	for key := range req.Env {
		if !envKeyPattern.MatchString(key) {
			return fmt.Errorf("dispatch: env key %q is not a valid shell variable name", key)
		}
	}
	if t := req.Timeout.Duration(); t > 0 && t < time.Second {
		return fmt.Errorf(`dispatch: timeout must be at least 1s (send a duration string like "30m" or a number of seconds)`)
	}
	return nil
}

// validateResources rejects req.Resources when it exceeds the target pool's configured job
// defaults. A pool with no configured defaults known to this service (opts.Pools didn't mention
// it, or the service was built without Pools at all) accepts any hint — there's nothing to
// validate against. See ResourceHint's doc comment for why this is validation-only, not applied
// sizing.
func (s *service) validateResources(req JobRequest) error {
	if req.Resources == nil {
		return nil
	}
	pc, ok := s.pools[req.Pool]
	if !ok || (pc.CPU <= 0 && pc.Memory <= 0) {
		return nil
	}
	if pc.CPU > 0 && req.Resources.CPU > pc.CPU {
		return fmt.Errorf("dispatch: requested cpu=%dMHz exceeds pool %q's job default cpu=%dMHz (per-dispatch sizing isn't supported yet — see docs/JOBS.md)", req.Resources.CPU, req.Pool, pc.CPU)
	}
	if pc.Memory > 0 && req.Resources.Memory > pc.Memory {
		return fmt.Errorf("dispatch: requested memory=%dMiB exceeds pool %q's job default memory=%dMiB (per-dispatch sizing isn't supported yet — see docs/JOBS.md)", req.Resources.Memory, req.Pool, pc.Memory)
	}
	return nil
}

// validateGPU refuses a GPU job in a pool that has no GPU of the backend it asks for. A job that
// asks for no GPU may still name a GPU pool: the caller chose it.
func (s *service) validateGPU(req JobRequest) error {
	if req.GPU == nil {
		return nil
	}
	pc := s.pools[req.Pool]
	switch {
	case pc.GPU == "":
		return fmt.Errorf("dispatch: pool %s has no GPU; leave pool empty and grove places a GPU job in a GPU pool (see `grove compute`)", req.Pool)
	case !req.GPU.WantsBackend(pc.GPU):
		return fmt.Errorf("dispatch: pool %s has %s GPUs, the job asks for %s", req.Pool, pc.GPU, req.GPU.Backend)
	}
	return nil
}

// validateXcode refuses an Xcode request on a pool that can't honour it: a Linux or sealed pool
// runs no shared Xcode, and a macOS pool without fleet.yaml hostXcode shares none.
func (s *service) validateXcode(req JobRequest) error {
	if !req.Xcode {
		return nil
	}
	pc := s.pools[req.Pool]
	switch {
	case pc.Isolated:
		return fmt.Errorf("dispatch: pool %s is sealed and has no Xcode to share; xcode jobs run on the shared macOS pool", req.Pool)
	case pc.OS != "darwin":
		return fmt.Errorf("dispatch: pool %s is not a macOS pool, so a job can't ask it for Xcode", req.Pool)
	case !pc.Xcode:
		return fmt.Errorf("dispatch: pool %s has no hostXcode in fleet.yaml, so none of its VMs carry Xcode", req.Pool)
	}
	return nil
}

func randomID() (string, error) {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("dispatch: generate id: %w", err)
	}
	return hex.EncodeToString(b), nil
}

// sealedVMLostExitCode is what `grove sandbox run` exits with when the sealed VM it was driving a
// job in stopped answering (internal/sandbox ExitLost). Only a sealed pool's jobs exit with it on
// grove's behalf, so only there does it mean StatusLost.
const sealedVMLostExitCode = 125

func artifactPrefix(id string) string {
	return "jobs/" + id + "/"
}

// imagePool is pool name's configuration with the image allow list as it is now (Options.AllowedImages).
// Everything that judges a job's environment image reads the pool through it.
func (s *service) imagePool(name string) PoolConfig {
	pc := s.pools[name]
	if s.opts.AllowedImages != nil {
		if allow, ok := s.opts.AllowedImages(name); ok {
			pc.AllowedImages = allow
		}
	}
	return pc
}

// taskImage is the image a build job's main task runs in ("" for the other kinds, whose
// templates don't take one): req.Environment once the pool allows it, else the pool's runner
// image. It refuses an environment on a pool that can't honour it. A shared macOS pool with
// toolchains enabled accepts an environment that carries a toolchain and runs it natively, with
// the pool's runner image as task_image (its template ignores it) and whatever Image says ignored.
func (s *service) taskImage(req JobRequest) (string, error) {
	pc := s.imagePool(req.Pool)
	if env := req.Environment; env != nil {
		switch {
		case pc.Isolated:
			return "", fmt.Errorf("dispatch: pool %s is sealed and does not support job environments", req.Pool)
		case pc.OS == "darwin":
			if env.Toolchain == nil || !pc.Toolchains {
				return "", fmt.Errorf("dispatch: pool %s is macOS and accepts a job environment only with a toolchain, on a pool with toolchains enabled", req.Pool)
			}
			if len(env.Image) > maxImageRef {
				return "", fmt.Errorf("dispatch: environment image exceeds %d bytes", maxImageRef)
			}
			image, err := RunnerImageOrDefault(pc.RunnerImage)
			if err != nil {
				return "", fmt.Errorf("dispatch: pool %s runner image: %w", req.Pool, err)
			}
			return image, nil
		case len(pc.AllowedImages) == 0:
			return "", fmt.Errorf("dispatch: pool %s has no environments.allow in fleet.yaml, so it accepts no job environment", req.Pool)
		}
		if err := ValidateEnvironmentImage(env.Image, pc.AllowedImages); err != nil {
			return "", fmt.Errorf("dispatch: %w", err)
		}
		return env.Image, nil
	}
	if req.Kind != KindBuild {
		return "", nil
	}
	image, err := RunnerImageOrDefault(pc.RunnerImage)
	if err != nil {
		return "", fmt.Errorf("dispatch: pool %s runner image: %w", req.Pool, err)
	}
	return image, nil
}

// pinEnvironment returns req with an environment image given as "<registry>/<repository>:<tag>"
// replaced by "<registry>/<repository>@sha256:<digest>", resolved through Options.ImageResolver.
// It acts only on a tagged image whose repository the (shared Linux) pool allows; everything else
// is returned unchanged for taskImage to judge, so a digest, a macOS toolchain job or a pool with
// no allow list behave exactly as before. A tag that cannot be resolved is an error naming the
// image; it is never used as it is.
func (s *service) pinEnvironment(ctx context.Context, req JobRequest) (JobRequest, error) {
	env := req.Environment
	pc := s.imagePool(req.Pool)
	if env == nil || s.opts.ImageResolver == nil || strings.Contains(env.Image, "@") ||
		pc.Isolated || pc.OS == "darwin" || len(pc.AllowedImages) == 0 {
		return req, nil
	}
	repo, ok := ParseTagRef(env.Image)
	if !ok {
		return req, nil // taskImage says what is wrong with it
	}
	if err := checkRepository(repo); err != nil {
		return req, fmt.Errorf("dispatch: environment image: %w", err)
	}
	if !repositoryAllowed(repo, pc.AllowedImages) {
		return req, fmt.Errorf("dispatch: environment image repository %q is not allowed by pool's environments.allow", repo)
	}
	pinned, err := s.opts.ImageResolver.ResolveTag(ctx, env.Image)
	if err != nil {
		return req, fmt.Errorf("dispatch: environment image %q: could not resolve the tag to a digest: %w", env.Image, err)
	}
	if !strings.HasPrefix(pinned, repo+"@") {
		return req, fmt.Errorf("dispatch: environment image %q: resolver answered %q, which is not a digest of that repository", env.Image, pinned)
	}
	pinnedEnv := *env
	pinnedEnv.Image = pinned
	req.Environment = &pinnedEnv
	return req, nil
}

func (s *service) Submit(ctx context.Context, req JobRequest) (*Job, bool, error) {
	if req.Private != nil {
		return s.submitPrivate(ctx, req)
	}
	if err := validate(req); err != nil {
		return nil, false, err
	}
	// A job that names no pool is placed from its description; from here on it has one, as if
	// the caller had named it (record, meta, fallback and status alike).
	if req.Pool == "" {
		pool, err := s.placePool(ctx, req)
		if err != nil {
			return nil, false, err
		}
		req.Pool = pool
	}
	if err := s.validateResources(req); err != nil {
		return nil, false, err
	}
	if err := s.validateXcode(req); err != nil {
		return nil, false, err
	}
	if err := s.validateGPU(req); err != nil {
		return nil, false, err
	}
	gpuMinMiB, err := s.gpuMinMiB(ctx, req)
	if err != nil {
		return nil, false, err
	}
	// A tag becomes a digest here, before anything else looks at the image: from this line on the
	// job carries only the pinned reference (record, meta and task_image alike).
	req, err = s.pinEnvironment(ctx, req)
	if err != nil {
		return nil, false, err
	}
	taskImage, err := s.taskImage(req)
	if err != nil {
		return nil, false, err
	}

	if req.IdempotencyKey != "" {
		// Two submits with one key must not both miss the lookup and both dispatch.
		defer s.lockJob("idempotency\x00" + req.SubmittedBy + "\x00" + req.IdempotencyKey)()
		if rec, ok := s.store.findByIdempotencyKey(req.IdempotencyKey, req.SubmittedBy); ok {
			job, err := s.reconcile(ctx, rec)
			if err != nil {
				return nil, false, err
			}
			return job, false, nil
		}
	}

	id, err := randomID()
	if err != nil {
		return nil, false, err
	}

	// Meta mapping follows docs/JOBS.md exactly (the images/jobs agent's authoritative dispatch
	// contract, shared with nomad/jobs/*.nomad.hcl): only "requester" is meta_required, and
	// run.sh treats an absent/empty optional key as "use the default" (e.g.
	// `timeout ${NOMAD_META_timeout_seconds:-3600}` — sending a literal "0" would instead run
	// `timeout 0`, killing the job immediately), so zero-valued fields must be omitted rather
	// than serialized as "0"/"null".
	meta := map[string]string{
		"requester": req.Requester,
	}
	if req.Repo != "" {
		meta["repo"] = req.Repo
	}
	if req.Ref != "" {
		meta["ref"] = req.Ref
	}
	if t := req.Timeout.Duration(); t > 0 {
		meta["timeout_seconds"] = strconv.FormatFloat(t.Seconds(), 'f', 0, 64)
	}
	// The armed private-repo credential (if any) never enters a shared pool's VM: its source task
	// gets a placeholder in the payload, and the worker's broker swaps the token in on the way to
	// github.com, exactly as for the job's own credentials. A sealed pool's VMs can't reach a
	// broker, and the broker swaps nothing for a host it doesn't serve (GitHub Enterprise), so
	// those get the token itself, in the payload only. Never env_json and never the record
	// persisted below. See Options.RepoAuth.
	cloneToken, repoCredentialUsed := s.repoCredential(req)
	var cloneEntry *broker.Entry
	if cloneToken != "" && !s.pools[req.Pool].Isolated && brokerServesRepo(req.Repo) {
		// Good for fetching this job's repository and nothing else (broker.Entry.CloneRepo): the
		// armed token can often write, and its placeholder must not. A github URL that names no
		// repository gets no credential at all, never an unbound placeholder or the token itself.
		cloneRepo, named := broker.CloneRepoOf(req.Repo)
		if !named {
			slog.Warn("dispatch: the job's repository URL names no github.com repository; dispatching without the clone credential", "id", id, "repo", req.Repo)
			cloneToken, repoCredentialUsed = "", false
		} else {
			if err := broker.CheckToken(cloneToken); err != nil {
				return nil, false, fmt.Errorf("dispatch: the armed clone credential: %w", err)
			}
			ph, err := broker.NewPlaceholder()
			if err != nil {
				return nil, false, fmt.Errorf("dispatch: mint placeholder: %w", err)
			}
			cloneEntry = &broker.Entry{Placeholder: ph, Job: id, Kind: broker.KindGitHub, Token: cloneToken, CloneRepo: cloneRepo}
			cloneToken = ph
		}
	}
	// Named secrets go the same way, and nowhere else: env_json below holds only the caller's
	// own Env and credential placeholders.
	secrets, err := s.secretValues(req)
	if err != nil {
		return nil, false, err
	}
	payload, err := encodePayload(req.Kind, Payload{CloneToken: cloneToken, Secrets: secrets, Script: req.Script})
	if err != nil {
		return nil, false, err
	}
	if len(payload) > MaxPayloadBytes {
		return nil, false, fmt.Errorf("dispatch: the job's script and named secrets are %d bytes together; a dispatch carries at most %d (Nomad's payload limit)", len(payload), MaxPayloadBytes)
	}
	env := req.Env
	// Credentials: the job gets placeholders in its env; the tokens stay in the in-memory
	// registry, which its worker's broker reads. A sealed pool's VMs can't reach a broker.
	if len(req.Credentials) > 0 && s.pools[req.Pool].Isolated {
		return nil, false, fmt.Errorf("dispatch: pool %s is sealed and its jobs can't reach the credential broker; send credentials only to a shared pool", req.Pool)
	}
	if len(req.Credentials) > 0 && s.pools[req.Pool].Untrusted {
		return nil, false, fmt.Errorf("dispatch: pool %s is a cloud node pool, which grove trusts with no credential; send credentials only to a pool of your own machines", req.Pool)
	}
	if len(req.Credentials) > 0 && s.pools[req.Pool].NoBroker {
		return nil, false, fmt.Errorf("dispatch: pool %s is a GPU node pool, which runs no credential broker; send credentials only to a VM pool", req.Pool)
	}
	placeholders, err := mintPlaceholders(req.Credentials)
	if err != nil {
		return nil, false, err
	}
	env = withPlaceholders(env, placeholders)
	entries := credentialEntries(id, req.Credentials, placeholders)
	recPlaceholders := placeholders
	if cloneEntry != nil {
		entries = append(entries, *cloneEntry)
		recPlaceholders = withPlaceholders(placeholders, map[string]string{clonePlaceholderKey: cloneEntry.Placeholder})
	}
	if len(entries) > 0 {
		if err := s.creds.Put(id, entries); err != nil {
			return nil, false, fmt.Errorf("dispatch: %w", err)
		}
	}
	if len(env) > 0 {
		envJSON, err := json.Marshal(env)
		if err != nil {
			s.creds.RemoveJob(id)
			return nil, false, fmt.Errorf("dispatch: marshal env: %w", err)
		}
		meta["env_json"] = string(envJSON)
	}
	if len(req.Meta) > 0 {
		metaJSON, err := json.Marshal(req.Meta)
		if err != nil {
			s.creds.RemoveJob(id)
			return nil, false, fmt.Errorf("dispatch: marshal meta: %w", err)
		}
		meta["grove_meta_json"] = string(metaJSON)
	}
	meta["artifact_prefix"] = artifactPrefix(id)
	// Only a sealed pool's driver reruns a job; the other templates accept the key and ignore it.
	if s.pools[req.Pool].Isolated {
		meta["retry_lost"] = strconv.FormatBool(req.retryLost())
	}
	// The image the build's main task runs in is chosen here and only here: the validated
	// environment, else the pool's runner image. A caller's Meta never reaches it (Meta rides in
	// grove_meta_json). build.nomad.hcl interpolates it and fails closed when it is missing.
	if taskImage != "" {
		meta["task_image"] = taskImage
	}
	// The toolchain a worker installs is the validated one, re-marshalled here and only here:
	// never the caller's bytes, and never anything from Meta. The hash is derived from it.
	if req.Environment != nil && req.Environment.Toolchain != nil {
		meta["toolchain_json"] = req.Environment.Toolchain.canonical()
		meta["toolchain_hash"] = req.Environment.Toolchain.hash()
	}

	name := gpuJobName(jobNameFor(req, req.Pool), gpuMinMiB)
	if gpuMinMiB > 0 {
		if err := s.registerGPUVariant(ctx, req, gpuMinMiB); err != nil {
			s.creds.RemoveJob(id)
			return nil, false, err
		}
	}
	res, err := s.dispatchNew(ctx, name, meta, payload, id)
	if err != nil {
		s.creds.RemoveJob(id)
		s.notDispatched(ctx, id, req, name, gpuMinMiB, err)
		return nil, false, fmt.Errorf("dispatch %s: %w", name, err)
	}

	now := time.Now().UTC()
	rec := &record{
		Job: Job{
			ID:                 id,
			Request:            withoutCaller(withRedactedCredentials(withRedactedEnv(req))),
			Status:             StatusPending,
			SubmittedAt:        now,
			Meta:               req.Meta,
			RepoCredentialUsed: repoCredentialUsed,
			Untrusted:          s.pools[req.Pool].Untrusted,
		},
		NomadJobID:   res.DispatchedJobID,
		Placeholders: recPlaceholders,
		GPUMinMiB:    gpuMinMiB,
	}
	if err := s.store.put(rec); err != nil {
		s.creds.RemoveJob(id)
		return nil, false, fmt.Errorf("dispatch: persist job %s: %w", id, err)
	}
	job := rec.Job
	return &job, true, nil
}

// dispatchCommitWindow is how long after a Dispatch that errored grove keeps looking for a copy
// Nomad may still have made of it (assumption A7 in spec/README.md: a dispatch Nomad has not
// committed by then never commits).
const dispatchCommitWindow = 10 * time.Minute

// dispatchNew dispatches a new job's first copy under its grove id as Nomad's idempotency token,
// when the client can (nomad.TokenDispatcher), so that a copy made by a Dispatch that errored can
// still be found and stopped (notDispatched).
func (s *service) dispatchNew(ctx context.Context, name string, meta map[string]string, payload []byte, id string) (*nomad.DispatchResult, error) {
	if td, ok := nomad.AsTokenDispatcher(s.nomad); ok {
		return td.DispatchWithToken(ctx, name, meta, payload, id)
	}
	return s.nomad.Dispatch(ctx, name, meta, payload)
}

// notDispatched handles a Dispatch that answered with an error. The caller is told the submit was
// refused, but an error does not prove Nomad made no copy: it may have committed the dispatch and
// then timed out, or commit it later. So grove stops any copy carrying the job's token now, and
// keeps a record of the refused submit (failed, never returned by an idempotency key lookup) that
// the reconcile sweep uses to look again until dispatchCommitWindow has passed (sweepNotDispatched).
// Without a token there is nothing to look for, and nothing is kept, as before.
func (s *service) notDispatched(ctx context.Context, id string, req JobRequest, name string, gpuMinMiB int, dispatchErr error) {
	td, ok := nomad.AsTokenDispatcher(s.nomad)
	if !ok {
		return
	}
	if n, err := td.StopDispatched(ctx, name, id); err != nil {
		slog.Warn("dispatch: could not yet check for a copy of a refused dispatch; the reconcile sweep will", "id", id, "job", name, "err", err)
	} else if n > 0 {
		slog.Warn("dispatch: stopped a copy Nomad made of a dispatch it answered with an error", "id", id, "job", name, "copies", n)
	}
	now := time.Now().UTC()
	until := now.Add(dispatchCommitWindow)
	reason := fmt.Sprintf("not dispatched: Nomad answered the dispatch with an error (%v); grove stops any copy of it Nomad made", dispatchErr)
	rec := &record{
		Job: Job{
			ID:            id,
			Request:       withoutCaller(withRedactedCredentials(withRedactedEnv(req))),
			Status:        StatusFailed,
			SubmittedAt:   now,
			FinishedAt:    &now,
			FailureReason: &reason,
			Meta:          req.Meta,
		},
		NotDispatched: true,
		SweepUntil:    &until,
		GPUMinMiB:     gpuMinMiB,
	}
	if err := s.store.put(rec); err != nil {
		slog.Warn("dispatch: could not record a refused dispatch", "id", id, "err", err)
	}
}

// sweepNotDispatched looks once more, for every refused dispatch still inside its commit window
// (and once after it), for a copy Nomad made, and stops it. Run on every reconcile tick.
func (s *service) sweepNotDispatched(ctx context.Context, now time.Time) {
	td, ok := nomad.AsTokenDispatcher(s.nomad)
	if !ok {
		return
	}
	for _, r := range s.store.list() {
		if r.SweepUntil == nil {
			continue
		}
		func() {
			defer s.lockJob(r.ID)()
			rec, ok := s.store.get(r.ID)
			if !ok || rec.SweepUntil == nil {
				return
			}
			name := gpuJobName(jobNameFor(rec.Request, rec.Request.Pool), rec.GPUMinMiB)
			n, err := td.StopDispatched(ctx, name, rec.ID)
			if err != nil {
				slog.Warn("dispatch: checking for a copy of a refused dispatch failed", "id", rec.ID, "job", name, "err", err)
				return
			}
			if n > 0 {
				slog.Warn("dispatch: stopped a copy Nomad made of a dispatch it answered with an error", "id", rec.ID, "job", name, "copies", n)
			}
			if now.After(*rec.SweepUntil) {
				rec.SweepUntil = nil
				if err := s.store.put(rec); err != nil {
					slog.Warn("dispatch: persist job failed", "id", rec.ID, "err", err)
				}
			}
		}()
	}
}

// RedactedEnvValue replaces every env value in the job history and in every Job handed back: the
// values went to Nomad with the dispatch and are often credentials, so the record keeps only
// which variables a job ran with.
const RedactedEnvValue = "[redacted]"

// withRedactedEnv returns req with a fresh Env whose values are RedactedEnvValue, leaving the
// caller's map untouched.
func withRedactedEnv(req JobRequest) JobRequest {
	if len(req.Env) == 0 {
		return req
	}
	env := make(map[string]string, len(req.Env))
	for k := range req.Env {
		env[k] = RedactedEnvValue
	}
	req.Env = env
	return req
}

// withoutCaller drops the submitter's grants from the request a record keeps: they decided this
// dispatch's clone token and nothing later reads them.
func withoutCaller(req JobRequest) JobRequest {
	req.Caller = grant.Caller{}
	return req
}

// repoCredential returns the control plane's armed private-repo credential for this job's
// repository, and whether there is one. Only build and agent jobs clone, so only they get one,
// and only when RepoAuth allows req.Caller, the principal the API authenticated: a dispatch
// credential alone is not enough. A submitter that isn't allowed gets a job with no token, the
// same as for a repository out of scope.
//
// A caller that set GH_TOKEN or GIT_TOKEN in its own env gets none: an explicit per-job credential
// is more specific than the fleet-wide armed one, and the source task clones with the caller's
// value instead (see nomad/jobs/*.nomad.hcl).
func (s *service) repoCredential(req JobRequest) (string, bool) {
	if s.opts.RepoAuth == nil || req.Repo == "" {
		return "", false
	}
	if s.pools[req.Pool].NoBroker || s.pools[req.Pool].Untrusted {
		// A GPU or cloud node runs no credential broker, and the token itself never goes to a machine's
		// jobs on a shared pool: such a job clones public repositories only.
		return "", false
	}
	if req.Kind != KindBuild && req.Kind != KindAgent {
		return "", false
	}
	if req.Env["GH_TOKEN"] != "" || req.Env["GIT_TOKEN"] != "" {
		return "", false
	}
	token, ok := s.opts.RepoAuth.TokenFor(req.Repo, req.Caller)
	if !ok || token == "" || strings.ContainsAny(token, "\n\r") {
		return "", false
	}
	return token, true
}

// brokerServesRepo reports whether repoURL's host is one the broker swaps a github credential
// for, so that a placeholder clones it.
func brokerServesRepo(repoURL string) bool {
	u, err := url.Parse(repoURL)
	if err != nil || u.Scheme != "https" || u.Port() != "" {
		return false
	}
	return slices.Contains(broker.KindGitHub.Hosts(), strings.ToLower(u.Hostname()))
}

// secretValues resolves the job's named secrets now, so a rotated secret reaches the next job with
// no re-registration. The values exist only for this dispatch, and only in its payload (see
// payload.go): never dispatch meta, which every task of the job sees, and never the stored record,
// which keeps req (names only).
func (s *service) secretValues(req JobRequest) (map[string]string, error) {
	if len(req.Secrets) == 0 {
		return nil, nil
	}
	if s.pools[req.Pool].Untrusted {
		// A cloud node's owner can read everything its jobs hold, and another node of the same
		// Nomad node pool may read this job's allocation (and so its payload) by id.
		return nil, fmt.Errorf("dispatch: pool %s is a cloud node pool, which grove trusts with no named secret", req.Pool)
	}
	if s.opts.Secrets == nil {
		return nil, fmt.Errorf("dispatch: named secrets are not configured on this control plane")
	}
	values, err := s.opts.Secrets.Resolve(req.Secrets)
	if err != nil {
		return nil, fmt.Errorf("dispatch: %w", err)
	}
	secrets := make(map[string]string, len(req.Secrets))
	for _, name := range req.Secrets {
		secrets[name] = values[name]
	}
	return secrets, nil
}

func isTerminal(status Status) bool {
	switch status {
	case StatusSuccess, StatusFailed, StatusCanceled, StatusLost:
		return true
	default:
		return false
	}
}

func deriveStatus(alloc *nomad.Allocation) Status {
	switch alloc.ClientStatus {
	case "pending":
		return StatusPending
	case "running":
		return StatusRunning
	case "complete":
		if alloc.ExitCode != nil && *alloc.ExitCode == 0 {
			return StatusSuccess
		}
		return StatusFailed
	case "failed":
		return StatusFailed
	case "lost":
		return StatusLost
	case "unknown":
		// Nomad lost contact with the node (nomad/jobs: disconnect, replace = false). The job may
		// well still run there; grove treats it as lost after Options.UnknownGrace.
		return StatusRunning
	default:
		return StatusPending
	}
}

func latestAllocation(allocs []nomad.Allocation) nomad.Allocation {
	latest := allocs[0]
	for _, a := range allocs[1:] {
		if a.CreatedAt.After(latest.CreatedAt) {
			latest = a
		}
	}
	return latest
}

// reconcile refreshes rec.Job's status from Nomad's allocations, subject to the status TTL cache,
// and persists the refreshed record. Terminal jobs are never re-queried. It holds the job's lock
// and works on the record as stored now, whatever version the caller read: rec is overwritten
// with it, then updated in place.
func (s *service) reconcile(ctx context.Context, rec *record) (*Job, error) {
	defer s.lockJob(rec.ID)()
	return s.reconcileLocked(ctx, rec)
}

// reconcileLocked is reconcile for a caller that already holds rec's job lock.
func (s *service) reconcileLocked(ctx context.Context, rec *record) (*Job, error) {
	if fresh, ok := s.store.get(rec.ID); ok {
		*rec = *fresh
	}
	if isTerminal(rec.Status) {
		job := rec.Job
		return &job, nil
	}

	s.mu.Lock()
	cached, ok := s.cache[rec.ID]
	s.mu.Unlock()
	if ok && time.Since(cached.at) < s.opts.StatusTTL {
		job := cached.job
		return &job, nil
	}

	allocs, err := s.nomad.ListAllocations(ctx, rec.NomadJobID)
	if err != nil {
		if errors.Is(err, nomad.ErrNotFound) {
			// The dispatched job no longer exists in Nomad — most commonly a dev/test Nomad agent
			// restarted with its data dir wiped, or the job was purged out from under us. It will
			// never report a status again, so there's nothing to keep polling for: mark it lost
			// rather than leaving it stuck non-terminal forever.
			return s.markLost(rec, fmt.Sprintf("nomad job %s not found (server restarted or job purged)", rec.NomadJobID))
		}
		return nil, fmt.Errorf("dispatch: list allocations for %s: %w", rec.ID, err)
	}

	var wait poolWait
	if len(allocs) == 0 && rec.Status == StatusPending {
		wait = s.poolWait(rec, time.Now().UTC())
		if wait.until.After(rec.SubmittedAt) && (rec.PendingSince == nil || wait.until.After(*rec.PendingSince)) {
			u := wait.until
			rec.PendingSince = &u
		}
		if now := time.Now().UTC(); wait.reason != "" && wait.until.IsZero() && now.Sub(rec.SubmittedAt) < overloadWait {
			rec.PendingSince = &now
		}
	}
	pendingFrom := rec.SubmittedAt
	if rec.PendingSince != nil && rec.PendingSince.After(pendingFrom) {
		pendingFrom = *rec.PendingSince
	}
	if len(allocs) == 0 && rec.Status == StatusPending && time.Since(pendingFrom) > s.opts.PendingTimeout {
		// Nomad still knows about the job but has never placed it — the fleet is full for this
		// pool, or a constraint (e.g. meta.pool) can't be satisfied by any current node. Waiting
		// longer won't help without an operator noticing, so stop showing it as merely "pending".
		// Stop and purge the dispatched job first: left in Nomad, it stays queued and runs the
		// moment a matching node joins, long after grove (and its caller) gave up on it.
		if err := s.nomad.StopJob(ctx, rec.NomadJobID, true); err != nil && !errors.Is(err, nomad.ErrNotFound) {
			return nil, fmt.Errorf("dispatch: stop unplaced job %s: %w", rec.ID, err)
		}
		reason := pendingTimeoutReason(s.opts.PendingTimeout)
		if wait.reason != "" {
			reason += "; " + wait.reason
		}
		return s.markLost(rec, reason)
	}

	updated := rec.Job
	if len(allocs) > 0 {
		alloc := latestAllocation(allocs)
		updated.Status = deriveStatus(&alloc)
		updated.AllocID = alloc.ID
		updated.Node = alloc.NodeName
		updated.ExitCode = alloc.ExitCode
		if updated.StartedAt == nil && alloc.ClientStatus != "pending" {
			t := alloc.CreatedAt
			updated.StartedAt = &t
		}
		if alloc.FinishedAt != nil {
			updated.FinishedAt = alloc.FinishedAt
		}

		if alloc.ExitCode != nil && *alloc.ExitCode == 124 {
			updated.TimedOut = true
		}
		sealedVMLost := s.pools[rec.Request.Pool].Isolated && alloc.ExitCode != nil && *alloc.ExitCode == sealedVMLostExitCode &&
			(updated.Status == StatusFailed || updated.Status == StatusSuccess)
		if sealedVMLost {
			// The job ran on the control plane, driving a sealed VM that stopped answering: the
			// job's fate is unknown, exactly like an allocation on a node Nomad lost.
			updated.Status = StatusLost
		}
		if alloc.Signal != nil {
			name := signalName(*alloc.Signal)
			updated.Signal = &name
		}
		if sealedVMLost {
			fr := "the sealed VM running the job stopped answering (see the job's log for which)"
			updated.FailureReason = &fr
		} else if alloc.FailureReason != "" {
			fr := alloc.FailureReason
			updated.FailureReason = &fr
		} else if updated.Status == StatusLost {
			fr := "allocation lost — worker or node became unreachable"
			updated.FailureReason = &fr
		}
		updated.Placement = &Placement{AllocID: alloc.ID, NodeID: alloc.NodeID}
		if node, nerr := s.nomad.GetNode(ctx, alloc.NodeID); nerr == nil && node != nil {
			updated.Placement.VMID = node.Meta["vm"]
			updated.Placement.WorkerID = node.Meta["host"]
		} // a GetNode error here is non-fatal — placement partially populated (AllocID/NodeID still set) beats failing the whole Get/List call over a node lookup blip.
		if s.pools[rec.Request.Pool].Isolated {
			s.applyAttempts(rec.ID, &updated)
		}
	}
	if len(allocs) > 0 && !s.pools[rec.Request.Pool].Isolated && !s.pools[runPool(rec)].Isolated {
		// A shared pool's lost job: grove reruns it, within its budget, or ends it (reschedule.go).
		if job, handled, err := s.handleLosses(ctx, rec, &updated, allocs); handled {
			return job, err
		}
		if updated.Status == StatusSuccess || updated.Status == StatusFailed {
			s.recordExit(ctx, &updated, latestAllocation(allocs))
		}
	}

	if updated.Status == StatusPending {
		if evals, everr := s.nomad.JobEvaluations(ctx, rec.NomadJobID); everr != nil {
			// Best-effort, same rationale as the GetNode lookup above — a diagnostics lookup
			// failing shouldn't fail the whole reconcile.
			slog.Warn("dispatch: job evaluations lookup failed", "id", rec.ID, "err", everr)
		} else {
			updated.PendingReason = pendingReason(evals)
			if len(allocs) == 0 {
				s.maybeFallBack(ctx, rec, &updated, evals)
				if wait.reason != "" {
					updated.PendingReason = wait.reason
					updated.QueuedUntil = nil
					if !wait.until.IsZero() {
						u := wait.until
						updated.QueuedUntil = &u
					}
				} else {
					updated.QueuedUntil = nil
				}
				if reason := s.unplaceableReason(rec, evals, time.Now().UTC()); reason != "" && !wait.exclusive {
					if err := s.nomad.StopJob(ctx, rec.NomadJobID, true); err != nil && !errors.Is(err, nomad.ErrNotFound) {
						return nil, fmt.Errorf("dispatch: stop unplaceable job %s: %w", rec.ID, err)
					}
					return s.markEnded(rec, StatusFailed, reason)
				}
			}
		}
	} else {
		updated.PendingReason = ""
		updated.QueuedUntil = nil
	}

	rec.Job = updated
	if isTerminal(updated.Status) && s.artifacts != nil {
		// Reached once per job: a terminal record returns at the top of reconcile.
		// ctx is that of whoever first saw the job end, often a status request. A client that hangs
		// up must not end the one copy of the job's files (job 0b9841b9d086fd09, 2027-01-01).
		ctx = context.WithoutCancel(ctx)
		updated.ArtifactsError = s.collectSharedArtifacts(ctx, rec, &updated)
		rec.Job = updated
	}
	if isTerminal(updated.Status) && len(rec.Job.Artifacts) == 0 && s.artifacts != nil {
		if objs, aerr := s.artifacts.List(ctx, artifactPrefix(rec.ID)); aerr != nil {
			// Artifact listing is best-effort — a store hiccup shouldn't fail the whole
			// reconcile, since the running job itself already succeeded or failed on its own.
			slog.Warn("dispatch: listing artifacts failed", "id", rec.ID, "err", aerr)
		} else if len(objs) > 0 {
			arts := make([]Artifact, 0, len(objs))
			for _, obj := range objs {
				arts = append(arts, Artifact{
					Path:        obj.Path,
					URL:         "/api/v1/jobs/" + url.PathEscape(rec.ID) + "/artifacts/" + escapeArtifactPath(obj.Path),
					Size:        obj.Size,
					ContentType: obj.ContentType,
				})
			}
			updated.Artifacts = arts
			rec.Job = updated
		}
	}
	if err := s.store.put(rec); err != nil {
		return nil, fmt.Errorf("dispatch: persist job %s: %w", rec.ID, err)
	}
	if isTerminal(updated.Status) {
		s.creds.RemoveJob(rec.ID)
	}

	s.mu.Lock()
	s.cache[rec.ID] = cachedStatus{at: time.Now(), job: updated}
	s.mu.Unlock()

	job := updated
	return &job, nil
}

// maybeFallBack moves rec's unplaced job to its pool's fallback pool when it's due (see
// fallbackTarget), updating job to match. A failed move is logged and retried on the next
// reconcile; the job stays where it was meanwhile.
func (s *service) maybeFallBack(ctx context.Context, rec *record, job *Job, evals []nomad.Evaluation) {
	now := time.Now().UTC()
	probe := *rec
	probe.Job = *job
	target, reason := s.fallbackTarget(&probe, evals, now)
	job.PendingReason = probe.PendingReason
	if target == "" {
		return
	}
	if ready, err := s.poolHasReadyNode(ctx, target); err != nil {
		slog.Warn("dispatch: listing nodes for a fallback failed", "id", rec.ID, "to", target, "err", err)
		return
	} else if !ready {
		// Moving would only trade one wait for another, in a pool that can't run it either.
		job.PendingReason = fmt.Sprintf("%s; not moving to %s: it has no ready node", reason, target)
		return
	}
	if err := s.fallBack(ctx, rec, target, reason, now); err != nil {
		slog.Warn("dispatch: falling back to another pool failed", "id", rec.ID, "from", rec.Request.Pool, "to", target, "err", err)
		return
	}
	slog.Info("dispatch: job moved to its fallback pool", "id", rec.ID, "from", rec.Request.Pool, "to", target, "reason", reason)
	job.Fallback = rec.Fallback
	job.PendingReason = ""
}

// poolHasReadyNode says whether pool has a Nomad node that can take a job now: ready, eligible,
// not draining. A sealed pool's jobs run through the control plane's own client, not a node of
// the pool, so it always counts as ready here.
func (s *service) poolHasReadyNode(ctx context.Context, pool string) (bool, error) {
	if s.pools[pool].Isolated {
		return true, nil
	}
	nodes, err := s.nomad.ListNodes(ctx)
	if err != nil {
		return false, err
	}
	for _, n := range nodes {
		if n.Meta["pool"] == pool && n.Status == "ready" && !n.Drain && n.Eligibility != "ineligible" {
			return true, nil
		}
	}
	return false, nil
}

// applyAttempts folds a sealed pool's attempt record into job: the driver runs on the control
// plane's Nomad client, so Nomad's placement names that machine, and only the record says which VM
// ran the job. A job the driver quarantined ends failed, not lost: it is not to be resubmitted.
func (s *service) applyAttempts(id string, job *Job) {
	rec, ok, err := ReadAttempts(s.opts.AttemptsDir, id)
	if err != nil {
		slog.Warn("dispatch: reading attempt record failed", "id", id, "err", err)
		return
	}
	if !ok || len(rec.Attempts) == 0 {
		return
	}
	job.Attempts = rec.Attempts
	last := rec.Attempts[len(rec.Attempts)-1]
	if job.Placement == nil {
		job.Placement = &Placement{}
	}
	job.Placement.VMID = last.VM
	job.Placement.WorkerID = last.Worker
	if rec.Quarantined && job.Status == StatusLost {
		job.Status = StatusFailed
		job.Quarantined = true
		reason := "quarantined: " + rec.QuarantineReason
		job.FailureReason = &reason
	}
	// The history keeps the attempts once the job has ended; expireAttempts removes the record
	// a while later, not now, so a reconcile racing this one still reads the same record.
}

// attemptRecordGrace is how long an attempt record outlives its job's end (or, for a job grove
// doesn't know, its last write) before expireAttempts removes it.
const attemptRecordGrace = time.Hour

// expireAttempts removes attempt records whose job ended (and whose record was last written) more
// than attemptRecordGrace ago, and stray ones that weren't written to for a day.
func (s *service) expireAttempts(now time.Time) {
	entries, err := os.ReadDir(s.opts.AttemptsDir)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			slog.Warn("dispatch: listing attempt records failed", "err", err)
		}
		return
	}
	for _, e := range entries {
		id, ok := strings.CutSuffix(e.Name(), ".json")
		if !ok || !jobIDPattern.MatchString(id) {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		ended := info.ModTime()
		expired := false
		if rec, known := s.store.get(id); known {
			if rec.FinishedAt != nil && rec.FinishedAt.After(ended) {
				ended = *rec.FinishedAt
			}
			expired = isTerminal(rec.Status) && now.Sub(ended) > attemptRecordGrace
		} else {
			expired = now.Sub(ended) > 24*time.Hour
		}
		if expired {
			if err := RemoveAttempts(s.opts.AttemptsDir, id); err != nil {
				slog.Warn("dispatch: removing attempt record failed", "id", id, "err", err)
			}
		}
	}
}

// pendingTimeoutPrefix starts the FailureReason of a job marked lost for never being placed.
const pendingTimeoutPrefix = "no allocation within "

func pendingTimeoutReason(timeout time.Duration) string {
	return fmt.Sprintf("%s%s (fleet full or constraint unmatchable)", pendingTimeoutPrefix, timeout)
}

// stopLeakedUnplaced stops and purges the Nomad job of every job already marked lost for never
// being placed. Versions before the pending-timeout path stopped the job left it queued in Nomad,
// where it would run, unwatched, the moment a matching node joined. Stopping an already-gone job
// is a no-op, so this is safe to run on every start.
func (s *service) stopLeakedUnplaced(ctx context.Context) {
	for _, rec := range s.store.list() {
		if rec.Status != StatusLost || rec.NomadJobID == "" || rec.FailureReason == nil ||
			!strings.HasPrefix(*rec.FailureReason, pendingTimeoutPrefix) {
			continue
		}
		if err := s.nomad.StopJob(ctx, rec.NomadJobID, true); err != nil && !errors.Is(err, nomad.ErrNotFound) {
			slog.Warn("dispatch: could not stop a lost job's unplaced Nomad job", "id", rec.ID, "nomadJob", rec.NomadJobID, "err", err)
		}
	}
}

// markLost marks rec StatusLost with reason, persists it, refreshes the status cache, and returns
// the updated Job. Used by reconcile when Nomad no longer knows about rec's dispatched job (a 404
// — the server restarted with a wiped data dir, or the job was purged) or when a job has sat
// pending longer than Options.PendingTimeout without ever getting an allocation.
func (s *service) markLost(rec *record, reason string) (*Job, error) {
	return s.markEnded(rec, StatusLost, reason)
}

// unplaceableReason returns why rec's job can never be placed ("" if it isn't known to be stuck):
// it has waited out the grace, its pool (the fallback pool once it moved) shows no eligible node,
// and the fleet knows the cause. A job that can still fall back to another pool is left to it.
func (s *service) unplaceableReason(rec *record, evals []nomad.Evaluation, now time.Time) string {
	waitingFrom := rec.SubmittedAt
	if rec.PendingSince != nil && rec.PendingSince.After(waitingFrom) {
		waitingFrom = *rec.PendingSince // a requeued job waits afresh
	}
	if s.opts.PoolHealth == nil || now.Sub(waitingFrom) < s.opts.UnplaceableGrace || !noPoolNodes(evals) {
		return ""
	}
	pool := rec.Request.Pool
	if rec.Fallback != nil {
		pool = rec.Fallback.To
	} else if fb := s.pools[pool].Fallback; fb != "" && !effectivePin(rec.Request) {
		if _, ok := s.pools[fb]; ok {
			return ""
		}
	}
	if s.pools[pool].Isolated {
		return "" // runs on the control plane, not on an enrolled VM
	}
	return s.opts.PoolHealth.UnplaceableReason(pool)
}

// poolWait is what the PoolWaiter says about rec's pool right now.
type poolWait struct {
	reason    string
	until     time.Time
	exclusive bool
}

func (s *service) poolWait(rec *record, now time.Time) poolWait {
	waiter, ok := s.opts.PoolHealth.(PoolWaiter)
	if !ok {
		return poolWait{}
	}
	pool := rec.Request.Pool
	if rec.Fallback != nil {
		pool = rec.Fallback.To
	}
	if s.pools[pool].Isolated {
		return poolWait{} // the sealed driver waits for its own machines
	}
	reason, until, exclusive := waiter.WaitReason(pool, now)
	if reason == "" {
		return poolWait{}
	}
	return poolWait{reason: reason, until: until, exclusive: exclusive}
}

// markEnded marks rec with a terminal status and reason; see markLost.
func (s *service) markEnded(rec *record, status Status, reason string) (*Job, error) {
	now := time.Now().UTC()
	rec.Status = status
	rec.FailureReason = &reason
	rec.FinishedAt = &now
	rec.PendingReason = ""
	s.creds.RemoveJob(rec.ID)
	if err := s.store.put(rec); err != nil {
		return nil, fmt.Errorf("dispatch: persist job %s: %w", rec.ID, err)
	}

	s.mu.Lock()
	s.cache[rec.ID] = cachedStatus{at: time.Now(), job: rec.Job}
	s.mu.Unlock()

	job := rec.Job
	return &job, nil
}

// pendingReason summarizes why Nomad hasn't placed a job yet from its evaluations' FailedTGAllocs
// (see nomad.AllocationMetric), for Job.PendingReason. evals is Nomad's own ordering (most recent
// first); the first evaluation carrying a placement-failure metric wins. Returns "" when there's
// nothing to report yet (no evaluations at all, or none have recorded a placement failure — e.g.
// the job was *just* dispatched and Nomad hasn't run a scheduling pass on it yet).
func pendingReason(evals []nomad.Evaluation) string {
	for _, e := range evals {
		for _, m := range e.FailedTGAllocs {
			var reasons []string
			if n := sumCounts(m.ConstraintFiltered); n > 0 {
				reasons = append(reasons, fmt.Sprintf("constraint filtered (%s)", describeCounts(m.ConstraintFiltered)))
			}
			if n := sumCounts(m.DimensionExhausted); n > 0 {
				reasons = append(reasons, fmt.Sprintf("resources exhausted (%s)", describeCounts(m.DimensionExhausted)))
			}
			if n := sumCounts(m.ClassFiltered); n > 0 {
				reasons = append(reasons, fmt.Sprintf("node class filtered (%s)", describeCounts(m.ClassFiltered)))
			}
			available := sumCounts(m.NodesAvailable)
			if len(reasons) == 0 && available == 0 {
				return fmt.Sprintf("no nodes available in any datacenter (%d nodes evaluated)", m.NodesEvaluated)
			}
			if len(reasons) == 0 {
				continue // this metric didn't explain a filter — keep looking at other task groups/evals
			}
			return fmt.Sprintf("%s — %d/%d nodes available", strings.Join(reasons, ", "), available, m.NodesEvaluated)
		}
		if e.Status == "blocked" && e.StatusDescription != "" {
			return e.StatusDescription
		}
	}
	return ""
}

// sumCounts totals an AllocationMetric count map's values (e.g. how many nodes a constraint
// filtered out, across every distinct constraint description).
func sumCounts(m map[string]int) int {
	total := 0
	for _, v := range m {
		total += v
	}
	return total
}

// describeCounts renders an AllocationMetric count map as "key=n, key=n", sorted by key for
// deterministic output.
func describeCounts(m map[string]int) string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, fmt.Sprintf("%s=%d", k, m[k]))
	}
	return strings.Join(parts, ", ")
}

// RunReconciler implements Service.RunReconciler.
func (s *service) RunReconciler(ctx context.Context, interval time.Duration) error {
	s.stopLeakedUnplaced(ctx)

	tick := func() {
		s.sweepNotDispatched(ctx, time.Now().UTC())
		recs := s.store.list()
		for i := range recs {
			if isTerminal(recs[i].Status) {
				continue
			}
			if _, err := s.reconcile(ctx, &recs[i]); err != nil {
				slog.Warn("dispatch: reconcile sweep failed for job", "id", recs[i].ID, "err", err)
			}
		}
		s.expireArtifacts(ctx, time.Now().UTC())
		s.expireAttempts(time.Now().UTC())
	}

	tick()

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			tick()
		}
	}
}

// signalName maps common Unix signal numbers to their conventional names; anything else falls
// back to a numeric label rather than guessing.
func signalName(n int) string {
	switch n {
	case 1:
		return "SIGHUP"
	case 2:
		return "SIGINT"
	case 3:
		return "SIGQUIT"
	case 6:
		return "SIGABRT"
	case 9:
		return "SIGKILL"
	case 15:
		return "SIGTERM"
	default:
		return fmt.Sprintf("signal %d", n)
	}
}

// escapeArtifactPath url-escapes each "/"-separated segment of an artifact path individually and
// rejoins with "/", so a path with subdirectories keeps its slashes literal while every other
// character is safely embedded in the download URL.
func escapeArtifactPath(p string) string {
	parts := strings.Split(p, "/")
	for i, part := range parts {
		parts[i] = url.PathEscape(part)
	}
	return strings.Join(parts, "/")
}

func (s *service) Get(ctx context.Context, id string) (*Job, error) {
	rec, ok := s.store.get(id)
	if !ok {
		return nil, ErrNotFound
	}
	return s.reconcile(ctx, rec)
}

func (s *service) List(ctx context.Context) ([]Job, error) {
	recs := s.store.list()
	out := make([]Job, 0, len(recs))
	for i := range recs {
		job, err := s.reconcile(ctx, &recs[i])
		if err != nil {
			// Don't fail the whole list because one job's refresh failed — fall back to its
			// last known state.
			out = append(out, recs[i].Job)
			continue
		}
		out = append(out, *job)
	}
	return out, nil
}

// allocIDFor resolves the current allocation id for a job, reconciling from Nomad if the store's
// cached AllocID is still empty. Shared by Logs and LogLines.
//
// follow=false does a single check and returns ErrNoAllocationYet immediately if there's still no
// allocation — no waiting. follow=true instead polls (see allocationPollInterval) until an
// allocation appears, the job reaches a terminal status, or ctx is done (a caller wanting a
// bounded wait should derive ctx via context.WithTimeout/WithDeadline before calling — the HTTP
// handler does this for the `?wait=` query), at which point it also returns ErrNoAllocationYet.
func (s *service) allocIDFor(ctx context.Context, id string, follow bool) (string, error) {
	rec, ok := s.store.get(id)
	if !ok {
		return "", ErrNotFound
	}

	allocID, err := s.resolveAllocID(ctx, rec)
	if err != nil {
		return "", err
	}
	if allocID != "" {
		return allocID, nil
	}
	if !follow {
		return "", ErrNoAllocationYet
	}

	ticker := time.NewTicker(s.opts.AllocationPollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return "", ErrNoAllocationYet
		case <-ticker.C:
			allocID, err := s.resolveAllocID(ctx, rec)
			if err != nil {
				return "", err
			}
			if allocID != "" {
				return allocID, nil
			}
			if isTerminal(rec.Status) {
				// The job ran its whole life without ever getting an allocation (e.g. it was
				// canceled before Nomad placed it) — nothing will ever appear, so stop waiting.
				return "", ErrNoAllocationYet
			}
		}
	}
}

// resolveAllocID returns rec's current allocation id, forcing a fresh (uncached) reconcile
// against Nomad when the store doesn't already have one. rec is updated in place by reconcile, so
// repeated calls from allocIDFor's poll loop observe the latest known status/AllocID.
func (s *service) resolveAllocID(ctx context.Context, rec *record) (string, error) {
	if rec.AllocID != "" {
		return rec.AllocID, nil
	}
	// Bypass the status cache so a poll loop actually re-queries Nomad every call instead of
	// replaying a stale "still no allocation" result for up to StatusTTL.
	s.mu.Lock()
	delete(s.cache, rec.ID)
	s.mu.Unlock()
	job, err := s.reconcile(ctx, rec)
	if err != nil {
		return "", err
	}
	return job.AllocID, nil
}

// streamContext decides how a Logs/LogLines call should ask Nomad for logs: nomadFollow is what's
// actually passed to nomad.Client.Logs, streamCtx is the context those calls (and any scan
// goroutines reading from them) should use, and cancel (non-nil only when a watcher was started)
// must be invoked once the caller is done reading, to stop that watcher goroutine.
//
// follow=false is untouched (nomadFollow=follow=false, streamCtx=ctx, cancel=nil) — a one-shot
// request never needs any of this. For follow=true it branches on whether id is *already*
// terminal:
//
//   - Already terminal: there's nothing left to "follow" — Nomad's AllocFS Logs API keeps a
//     follow=true stream open past task completion, waiting for frames that will never arrive
//     (this is the root cause of `curl .../logs?follow=1` hanging forever on an already-finished
//     job). So nomadFollow is downgraded to false: Nomad hands back the captured log and closes
//     the stream itself, the same as a plain `grove logs <id>` would get.
//   - Not yet terminal: nomadFollow stays true and watchForTerminal is started on a child context,
//     so that if/when the job goes terminal *while* the stream is open, the stream is severed
//     shortly after (rather than staying open for the caller's full context budget — up to the
//     HTTP handler's 10-minute `?wait=` default).
func (s *service) streamContext(ctx context.Context, id string, follow bool) (streamCtx context.Context, nomadFollow bool, cancel context.CancelFunc) {
	if !follow {
		return ctx, false, nil
	}
	if job, err := s.Get(ctx, id); err == nil && isTerminal(job.Status) {
		return ctx, false, nil
	}
	streamCtx, cancel = context.WithCancel(ctx)
	s.watchForTerminal(streamCtx, cancel, id)
	return streamCtx, true, cancel
}

// watchForTerminal polls id's job status (every Options.LogTerminalPollInterval) for as long as
// streamCtx is alive and, once the job is observed terminal, waits Options.LogStreamGracePeriod
// (giving Nomad a moment to deliver any log frames it already had buffered) and then calls cancel
// — which severs the underlying nomad.Client.Logs stream (see internal/nomad/client.go's Logs:
// it selects on ctx.Done() and closes its pipe with ctx.Err(), which mergedLogReader/LogLines's
// scan loop both treat as "this source is done" rather than a real error, so the caller sees a
// clean end of stream, not a failure).
func (s *service) watchForTerminal(streamCtx context.Context, cancel context.CancelFunc, id string) {
	go func() {
		ticker := time.NewTicker(s.opts.LogTerminalPollInterval)
		defer ticker.Stop()
		for {
			job, err := s.Get(streamCtx, id)
			if err == nil && isTerminal(job.Status) {
				select {
				case <-time.After(s.opts.LogStreamGracePeriod):
				case <-streamCtx.Done():
				}
				cancel()
				return
			}
			select {
			case <-streamCtx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
}

// cancelOnCloseReader wraps a ReadCloser so that Close also invokes cancel, stopping a
// watchForTerminal goroutine as soon as the caller is done with the stream instead of leaking it
// until the outer ctx's own deadline.
type cancelOnCloseReader struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (c *cancelOnCloseReader) Close() error {
	c.cancel()
	return c.ReadCloser.Close()
}

func (s *service) Logs(ctx context.Context, id string, follow bool) (io.ReadCloser, error) {
	allocID, err := s.allocIDFor(ctx, id, follow)
	if err != nil {
		return nil, err
	}
	streamCtx, nomadFollow, cancel := s.streamContext(ctx, id, follow)

	stdout, err := s.nomad.Logs(streamCtx, allocID, "main", "stdout", nomadFollow)
	if err != nil {
		if cancel != nil {
			cancel()
		}
		return nil, openLogErr("stdout", nomadFollow, err)
	}
	stderr, err := s.nomad.Logs(streamCtx, allocID, "main", "stderr", nomadFollow)
	if err != nil {
		stdout.Close()
		if cancel != nil {
			cancel()
		}
		return nil, openLogErr("stderr", nomadFollow, err)
	}
	rc := io.ReadCloser(newMergedLogReader(stdout, stderr))
	if !nomadFollow {
		if rc, err = logsOrGone(rc); err != nil {
			return nil, err
		}
	}
	if cancel != nil {
		rc = &cancelOnCloseReader{ReadCloser: rc, cancel: cancel}
	}
	return rc, nil
}

// logsOrGone waits for the first byte of a log that is read once, and answers ErrLogsGone when
// Nomad no longer has it. Without that a deleted log reads as an empty one.
func logsOrGone(rc io.ReadCloser) (io.ReadCloser, error) {
	br := bufio.NewReader(rc)
	if _, err := br.Peek(1); err != nil && logsGone(err) {
		rc.Close()
		return nil, ErrLogsGone
	}
	return struct {
		io.Reader
		io.Closer
	}{br, rc}, nil
}

// openLogErr is what a log that could not be opened is reported as. A stream still being followed
// keeps Nomad's own error: its job has not ended.
func openLogErr(stream string, nomadFollow bool, err error) error {
	if !nomadFollow && logsGone(err) {
		return ErrLogsGone
	}
	return fmt.Errorf("dispatch: %s logs: %w", stream, err)
}

// logsGone reports whether err is Nomad 2.0.7 saying it can't get at the allocation's files any more:
// it forgot the allocation ("alloc not found", "Unknown allocation"), the node dropped it, or the node
// was purged ("Unknown node") or is not connected ("No path to node"). A task that never started is a
// 404 too, and stays an empty log.
func logsGone(err error) bool {
	msg := strings.ToLower(err.Error())
	for _, s := range []string{"alloc not found", "unknown allocation", "unknown node", "no path to node"} {
		if strings.Contains(msg, s) {
			return true
		}
	}
	return strings.Contains(msg, "state for allocation") && strings.Contains(msg, "not found on client")
}

// LogLines streams stdout/stderr as discrete, stream-tagged lines. See the Service interface doc
// for the ordering caveat (best-effort across streams, same as Logs), and streamContext/
// watchForTerminal for how a follow=true stream is kept from hanging past its job's terminal
// status.
func (s *service) LogLines(ctx context.Context, id string, follow bool) (<-chan LogLine, error) {
	allocID, err := s.allocIDFor(ctx, id, follow)
	if err != nil {
		return nil, err
	}
	streamCtx, nomadFollow, cancel := s.streamContext(ctx, id, follow)

	stdout, err := s.nomad.Logs(streamCtx, allocID, "main", "stdout", nomadFollow)
	if err != nil {
		if cancel != nil {
			cancel()
		}
		return nil, openLogErr("stdout", nomadFollow, err)
	}
	stderr, err := s.nomad.Logs(streamCtx, allocID, "main", "stderr", nomadFollow)
	if err != nil {
		stdout.Close()
		if cancel != nil {
			cancel()
		}
		return nil, openLogErr("stderr", nomadFollow, err)
	}
	if !nomadFollow {
		if stdout, err = logsOrGone(stdout); err != nil {
			stderr.Close()
			return nil, err
		}
	}

	out := make(chan LogLine, 64)
	var wg sync.WaitGroup
	wg.Add(2)
	scan := func(r io.ReadCloser, stream string) {
		defer wg.Done()
		defer r.Close()
		sc := bufio.NewScanner(r)
		sc.Buffer(make([]byte, 64*1024), 1<<20)
		for sc.Scan() {
			select {
			case out <- LogLine{Stream: stream, Line: sc.Text(), Time: time.Now().UTC()}:
			case <-streamCtx.Done():
				return
			}
		}
	}
	go scan(stdout, "stdout")
	go scan(stderr, "stderr")
	go func() {
		wg.Wait()
		close(out)
		if cancel != nil {
			cancel()
		}
	}()
	return out, nil
}

func (s *service) Cancel(ctx context.Context, id string) error {
	defer s.lockJob(id)()
	rec, ok := s.store.get(id)
	if !ok {
		return ErrNotFound
	}
	if isTerminal(rec.Status) {
		// It already ended: its outcome stands (a finished job never turns into a canceled one).
		return nil
	}
	if err := s.nomad.StopJob(ctx, rec.NomadJobID, false); err != nil {
		return fmt.Errorf("dispatch: stop job %s: %w", id, err)
	}
	s.creds.RemoveJob(id)
	s.dropPrivateKey(rec)
	now := time.Now().UTC()
	rec.Status = StatusCanceled
	rec.FinishedAt = &now
	if err := s.store.put(rec); err != nil {
		return fmt.Errorf("dispatch: persist cancel for %s: %w", id, err)
	}
	s.mu.Lock()
	delete(s.cache, id)
	s.mu.Unlock()
	return nil
}

// mergedLogReader concatenates bytes from several readers as they arrive, closing all of them
// (and the pipe) once every source is drained or the reader is closed early.
type mergedLogReader struct {
	pr      *io.PipeReader
	closers []io.Closer
}

func newMergedLogReader(readers ...io.ReadCloser) io.ReadCloser {
	pr, pw := io.Pipe()
	var mu sync.Mutex
	var gone error // Nomad no longer has a source; any other source error just ends that source
	var wg sync.WaitGroup
	wg.Add(len(readers))
	for _, r := range readers {
		r := r
		go func() {
			defer wg.Done()
			buf := make([]byte, 32*1024)
			for {
				n, err := r.Read(buf)
				if n > 0 {
					mu.Lock()
					_, werr := pw.Write(buf[:n])
					mu.Unlock()
					if werr != nil {
						return
					}
				}
				if err != nil {
					if logsGone(err) {
						mu.Lock()
						gone = err
						mu.Unlock()
					}
					return
				}
			}
		}()
	}
	go func() {
		wg.Wait()
		pw.CloseWithError(gone)
	}()

	closers := make([]io.Closer, len(readers))
	for i, r := range readers {
		closers[i] = r
	}
	return &mergedLogReader{pr: pr, closers: closers}
}

func (m *mergedLogReader) Read(p []byte) (int, error) { return m.pr.Read(p) }

func (m *mergedLogReader) Close() error {
	for _, c := range m.closers {
		_ = c.Close()
	}
	return m.pr.Close()
}

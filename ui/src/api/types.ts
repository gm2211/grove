// Mirrors the Go JSON wire types in internal/dispatch, internal/orchard, internal/nomad.
// Keep in sync with ARCHITECTURE.md's "grove HTTP API (v1)" table.

export type JobKind = "build" | "agent" | "shell";

export type JobStatus =
  | "pending"
  | "running"
  | "success"
  | "failed"
  | "canceled"
  | "lost";

export interface JobRequest {
  kind: JobKind;
  pool: string;
  repo?: string;
  ref?: string;
  script: string;
  env?: Record<string, string>;
  secrets?: string[];
  // A duration string ("30m", "2h", "90s") or a number of SECONDS — never nanoseconds. See
  // internal/dispatch/duration.go's Duration type. Sent as a string; a completed Job.request
  // read back from the server round-trips as a string too (e.g. "2m0s").
  timeout?: string;
  meta?: Record<string, string>;
  requester?: string;
	/** Server-set enrolled device id. Client input is ignored. */
	submittedBy?: string;
}

export interface Principal {
	id: string;
	name: string;
	scopes: string[];
}

export interface Artifact {
  path: string;
  url: string;
  size: number;
}

export interface Job {
  id: string;
  request: JobRequest;
  status: JobStatus;
  allocId?: string;
  node?: string;
  exitCode?: number | null;
  submittedAt: string;
  startedAt?: string | null;
  finishedAt?: string | null;
  artifacts?: Artifact[];
  // Why an ended job's ./artifacts could not be copied back. Unset when it simply left nothing.
  artifactsError?: string;
  meta?: Record<string, string>;
  // Set only while status is "pending": why Nomad hasn't placed this job yet (constraint
  // filtered / resources exhausted / no nodes available), derived from its blocked evaluation.
  pendingReason?: string;
  failureReason?: string | null;
  // Where a sealed pool's job ran, one entry per run: a job whose VM died is rerun in another.
  attempts?: JobAttempt[];
  // Set on a failed job grove stopped running because it was lost on two different machines.
  quarantined?: boolean;
}

export interface JobAttempt {
  vm: string;
  worker?: string;
  startedAt: string;
  finishedAt?: string | null;
  outcome: "running" | "exited" | "lost" | "setup" | "canceled";
  exitCode?: number | null;
  reason?: string;
}

export type FleetEntryKind = "worker" | "vm" | "node";

export interface FleetCapacity {
  cpu?: number;
  memoryMiB?: number;
  vmSlots?: number;
}

export interface FleetEntry {
  name: string;
  kind: FleetEntryKind;
  host?: string;
  // Set for vm entries: which fleet.yaml pool the VM belongs to. Derived server-side from the VM
  // name, not from `labels` — Orchard VM labels are worker selectors the scheduler enforces, not
  // free-form metadata (see ARCHITECTURE.md's "Fleet spec" section).
  pool?: string;
  arch?: string;
  online: boolean;
  cordoned: boolean;
  status: string;
  capacity?: FleetCapacity;
  running: number;
  labels?: Record<string, string>;
  // Worker entries only: the owner's active snooze (RFC 3339 end, and "drain" | "now"), and every
  // reason the worker is paused for ("snooze", "health", "operator").
  snoozedUntil?: string;
  snoozeMode?: string;
  pauseReasons?: string[];
  /** Worker entries only: set while grove gives the Mac no new jobs because it is overloaded. */
  overloaded?: { since: string; reason: string };
  /** Worker entries only: the grove its broker last reported, and any update asked of it. */
  grove?: WorkerGrove;
  /** Worker entries only: the Tailscale its Mac runs, the latest release, and any update asked. */
  tailscale?: WorkerTailscale;
  raw?: Record<string, unknown>;
}

/**
 * What a machine says about its Tailscale (a worker's broker sync, `grove serve` for the control
 * plane). variant: "standalone" | "appstore" | "homebrew" | "linux" | "other". updateState is the
 * same set as GroveReport's. updateBlocked says why grove can't update it ("" when it can).
 */
export interface TailscaleReport {
  variant?: string;
  version?: string;
  /** A newer release installed on disk but not running yet. */
  installed?: string;
  /** The latest stable release, from pkgs.tailscale.com. */
  latest?: string;
  node?: string;
  backendState?: string;
  /** Tailscale's own auto-update preference: "on" | "off". */
  autoUpdate?: string;
  updateBlocked?: string;
  updateState?: string;
  updateError?: string;
  /** The last finished update, in words ("Tailscale 1.106.4 -> 1.106.5 (homebrew)"). */
  updateResult?: string;
  checkedAt?: string;
}

export interface WorkerTailscale extends TailscaleReport {
  reportedAt?: string;
  updateAvailable?: boolean;
  updateRequested?: boolean;
  requestedAt?: string;
}

export interface ControlPlaneTailscale extends TailscaleReport {
  updateAvailable?: boolean;
  /** The worker on the control plane's own Mac (same Tailscale node), whose update covers it. */
  sameMachineAs?: string;
}

/**
 * What a grove process says about itself (its broker's sync for a worker, `grove serve` for the
 * control plane). updateMode: "auto" | "manual" | "homebrew" | "unwritable" | "dev";
 * updateState: "" | "waiting-for-jobs" | "updating" | "up-to-date" | "restarting" | "failed".
 */
export interface GroveReport {
  version?: string;
  updateMode?: string;
  updateState?: string;
  updateError?: string;
  checkedAt?: string;
  /** The account the reporting grove runs as (a worker's broker: the worker's account). */
  account?: string;
}

export interface WorkerGrove extends GroveReport {
  /** Absent: the worker never reported (an older grove, or its broker isn't running). */
  reportedAt?: string;
  updateRequested?: boolean;
  requestedAt?: string;
}

/** A VM that can't take jobs, and why (GET /fleet `problems`, grove's fleet.Problems). */
export interface FleetProblem {
  kind: "needs-unlock" | "boot-loop" | "image-unavailable" | "failed" | "not-joined" | "worker-offline" | "job-check-failed" | "went-back" | "overloaded" | "deleted-under-job";
  /** Empty for a worker-offline, job-check-failed, went-back or overloaded problem, which is about a whole Mac. */
  vm: string;
  pool?: string;
  worker?: string;
  /** The account the worker runs as, when its broker reported it: whose keychain to unlock. */
  account?: string;
  restarts?: number;
  since?: string;
  detail: string;
}

export interface FleetResponse {
  workers: FleetEntry[];
  vms: FleetEntry[];
  nodes: FleetEntry[];
  /** Absent from an older control plane. */
  problems?: FleetProblem[];
  /** The control plane's own grove. Absent from an older control plane. */
  controlPlane?: GroveReport;
  /** The control plane machine's Tailscale. Absent from an older control plane. */
  controlPlaneTailscale?: ControlPlaneTailscale;
}

export interface HealthResponse {
  ok: boolean;
  orchard?: boolean;
  nomad?: boolean;
  version?: string;
  [key: string]: unknown;
}

/**
 * Whether the control plane currently holds a credential for cloning PRIVATE repositories, and
 * what it is scoped to. Off by default, armed only by an operator, and the token itself is never
 * returned by the API — `tokenFingerprint` is a short SHA-256 prefix so you can tell which
 * credential is loaded.
 */
export interface GitHubSourcingStatus {
  enabled: boolean;
  hosts?: string[];
  repos?: string[];
  tokenFingerprint?: string;
  enabledAt?: string;
  enabledBy?: string;
  expiresAt?: string;
  lastUsedAt?: string;
  /** Who, besides an operator, may submit a job that clones with it. Empty: operators only. */
  allow?: string[];
  /** Armed by an older grove: any submitter's job gets it until it expires. */
  legacy?: boolean;
  warning?: string;
}

export interface EnableGitHubSourcingRequest {
  token: string;
  hosts?: string[];
  repos?: string[];
  /** Duration string ("4h", "30m"). Omitted means 24h; the longest is 720h. */
  ttl?: string;
  /** Principal ids or "tag:<name>" whose jobs may clone with it. Omitted: operators only. */
  allow?: string[];
}

/**
 * A Mac that has run `grove setup`, reached this control plane over the tailnet, and is waiting
 * to be let in. Approving one is what mints its worker bootstrap and device credentials, so the
 * list is operator-scoped: the code alone is enough to approve.
 */
export interface PendingJoin {
  code: string;
  name: string;
  /** The address the request came from, verified against the connection. */
  tailnetIp: string;
  /** The MagicDNS name Tailscale gives the machine at that address, when it can name it. */
  node?: string;
  expiresAt: string;
  /** A request for a broker credential alone (the control plane's own worker). */
  brokerOnly?: boolean;
  /** A GPU node (Windows/WSL2 or Linux with an NVIDIA card) asking to join the cuda pool. */
  gpuNode?: boolean;
  /**
   * A worker by this name already exists and its broker credential is not bound to the machine
   * asking. The control plane refuses a plain approval: `grove join approve CODE --replace`.
   */
  replacesWorker?: boolean;
  /** Why: another machine asks for the name, or the worker's own address asks while it runs. */
  replaceReason?: "other-machine" | "live-worker";
}

/** GET /api/v1/emergency/cutoff (internal/server/handlers_cutoff.go CutoffStatus). */
export interface CutoffWorker {
  name: string;
  restoredAt?: string;
}

export interface CutoffStatus {
  engagedAt: string;
  by?: string;
  reason?: string;
  workers: CutoffWorker[] | null;
  engaged: boolean;
  confirm: string;
}

/** POST /api/v1/emergency/cutoff's answer (CutoffReport). */
export interface CutoffReport {
  cutoff: Omit<CutoffStatus, "engaged" | "confirm">;
  revokedCredentials: { id: string; name: string; scopes: string[] }[];
  severedRequests: number;
  droppedJoins: number;
  canceledJobs: string[];
  revokedNodeTokens: number;
  drainedNodes: string[];
  deletedVMs: string[];
  pausedWorkers: string[];
  errors?: string[];
  remaining?: string[];
}

/** POST /workers/{name}/tailscale/update, and one row of POST /fleet/tailscale/update. */
export interface TailscaleUpdateResponse {
  worker: string;
  requested: boolean;
  requestedAt?: string;
  version?: string;
  latest?: string;
  note?: string;
}

export interface FleetTailscaleUpdateResponse {
  workers: TailscaleUpdateResponse[];
  controlPlane: boolean;
  controlPlaneNote?: string;
}

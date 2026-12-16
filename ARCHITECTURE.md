# grove — architecture

grove turns a handful of always-on machines you already own (Apple Silicon Macs, a Linux box) into a
private cloud for CI builds, deploys and coding-agent sessions. One CLI, one control plane, reachable
only over your Tailscale tailnet.

## The layering

```text
CLI / orchestrator -> Grove API -> Nomad sandbox allocation (control plane)
                                      |
                              grove sandbox run
                                      |
                             Orchard worker -> Tart VM
                                      |         one offline job
                                      |         then delete VM
                              logs and artifacts
```

Current production submissions are offline-only for all three job kinds. See
[docs/OFFLINE.md](docs/OFFLINE.md) for rollout prerequisites; these descriptions and offline tests
do not certify the state of existing workers. Shared-pool material below is retained only where
needed to explain legacy records and infrastructure.


Three separate responsibilities, three separate systems, and the seams are deliberate:

| Layer | Owns | Never knows about |
|---|---|---|
| **Orchard** (our fork) | VM lifecycle: create, place, restart, TTL, delete | jobs, Nomad |
| **Nomad** | sandbox-runner scheduling on the control plane, queueing and logs | VMs, Tart, Orchard |
| **grove** | desired fleet state, job submission API, UI, install | — it's the only layer that sees both |

The VM is the job boundary. Nomad runs the sandbox driver on the control plane; no Nomad client
runs in an isolated guest. Each Linux or macOS guest has one slot, serves one job attempt and is
deleted afterwards. macOS concurrency is therefore bounded by the number of available macOS VMs.

## Machine roles

| Role | Runs | Where |
|---|---|---|
| `control-plane` | Orchard controller, Nomad server, grove server (API + UI), the artifact store (a local directory) | the always-on Linux box, or one Mac |
| `worker` | Orchard worker (+ tart), launchd-supervised | every Mac |
| `client` | just the `grove` CLI / MCP server pointed at the control plane | your laptop |

Everything dials **out** to the control plane over the tailnet. No inbound ports on any Mac.
Tailscale standalone variant (not App Store — that one doesn't start before login).

Control plane owns shared scheduling state; it is not a sole dispatcher. Every enrolled device
receives an independent, revocable `read + build + agent` credential and can inspect or submit
purpose-specific work. Raw shell jobs require operator credential or an explicitly issued
`dispatch:shell` scope (plain `dispatch` covers build + agent only); named secrets are rejected
by the offline admission policy.
Raw device tokens live only in that device's Keychain; control plane persists SHA-256 hashes.
Operator credential alone can enroll/revoke devices or mutate worker/VM state, except that a
credential with the parameterized scope `worker:snooze:<worker>` (granted to a Mac when it joins,
or issued by the operator) may snooze and wake that one worker. Compromise of
control-plane host still compromises cluster administration, so that host remains part of trusted
computing base even when most dispatch originates elsewhere.

Worker enrollment does not keep Orchard `admin:write`. Grove's Orchard issuer has only
`service-account:issue-worker`, which Orchard limits server-side to creating `grove-worker-*`
accounts with exactly `compute:write` and `compute:connect`.

## Recycling / hygiene

Every job attempt consumes a fresh VM. The sandbox runner marks it used before executing work,
then deletes it; an abandoned or previously used VM is never assigned to a later job. The fleet
reconciler recreates capacity from the configured VM image. TTL and drift reconciliation remain
additional lifecycle controls. Isolated guests run neither Nomad nor Tailscale, and hold no
Nomad or tailnet credentials. Legacy shared-node draining is retained for old fleet records.

## Repository layout and ownership

```
cmd/grove/                 main.go — cobra root
internal/cli/              one file per command; each registers itself via init() on Root
internal/config/           ~/.config/grove/config.yaml  (CONTRACT — see below)
internal/orchard/          Orchard client interface + impl over github.com/cirruslabs/orchard/pkg/client (fork)
internal/nomad/            Nomad client interface + impl over github.com/hashicorp/nomad/api
internal/fleet/            fleet.yaml spec → desired VMs; reconciler loop
internal/dispatch/         JobRequest → parameterized Nomad job; status; logs
internal/server/           HTTP API (/api/v1/…) + embedded UI; token auth
internal/gitauth/          operator-armed credential for cloning private repos (off by default)
internal/mcp/              MCP server (stdio) exposing dispatch/status/logs/fleet tools
internal/install/          role bootstrap: brew deps, launchd plists, configs, tailscale checks
ui/                        Vite + React + TS SPA; built output embedded by internal/server/ui.go
images/                    Packer templates: linux-worker, macos-worker (nomad + tailscale + tools)
nomad/jobs/                build.nomad.hcl, agent.nomad.hcl, shell.nomad.hcl (parameterized)
scripts/install.sh         curl | sh → brew tap + `grove install`
docs/                      INSTALL.md (written for Claude to follow), OPERATIONS.md, JOBS.md, IMAGES.md, MCP.md, ORCHESTRATOR.md
```

**Contract packages** (`config`, `orchard`, `nomad`, `dispatch`, `fleet` *types*) define the Go
interfaces every other package builds against. Implementations may change; the interfaces are the seam
that lets components be built in parallel. Extend interfaces additively.

## Fleet spec (`fleet.yaml`)

```yaml
pools:
  - name: linux
    image: ghcr.io/gm2211/grove-linux-worker:latest
    perWorker: 1            # VMs of this pool per online Orchard worker
    cpu: 4
    memory: 8192            # MiB
    ttl: 12h
    labels: {}               # extra Orchard *worker selectors* — see below, usually left empty
    workerSelector: {}      # only workers whose labels ⊇ this map; a capability, never a Mac's name
    network: isolated      # offline Softnet policy; no guest internet or host access
  - name: macos
    image: ghcr.io/gm2211/grove-macos-worker:latest
    network: isolated
    perWorker: 1
    cpu: 4
    memory: 8192
    ttl: 12h
```

Omitted `network` defaults to `isolated`. Explicit `network: shared` is legacy fleet
configuration only: production `grove serve` accepts no jobs there. Custom job environments,
GPU requests and `hostXcode` sharing are unavailable for offline execution. Images must already
contain the tools, dependencies and Linux runner image needed by their jobs.

Pool names are restricted to lowercase letters/digits, no dashes or dots (`fleet.Load`'s
validation) — VM names are parsed back as `<pool>-<worker>-<n>` (`fleet.ParseVMName`), and worker
names (real hostnames) routinely contain both, so the pool component must be unambiguous.

Reconciler: for each online, non-paused worker matching `workerSelector` that can get the pool's
image (a Mac that failed to while another runs it, or while it is a local Tart VM, is left out and
retried on a backoff, `fleet.ImageHolds`; a VM there still running a job stays until it is done),
ensure `perWorker` VMs
named `<pool>-<worker>-<n>` exist, `restart_policy: OnFailure`, `ttl_seconds` set, startup/shutdown
scripts from the pool. A VM's pool and host are never labelled — they're derived from its name and
its observed placement (`fleet.PoolAndHost`): pool from parsing the name, host from Orchard's
`worker` field once scheduled, falling back to the pinned worker while still pending. Missing →
create; extra → delete; spec drift (image/cpu/memory/diskSize/restartPolicy/ttl/scripts/network)
→ delete + recreate.

**Legacy shared-pool scaling.** Offline pools have fixed capacity. `maxPerWorker` (with an optional `minPerWorker`, default 0) replaces
`perWorker` with a range, and `grove serve` sizes the pool from its queue (`internal/fleet/autoscale.go`):

- **Scale up:** while jobs have waited unplaced in the pool for 30s, add one VM on the matching
  worker with the most free memory that fits it (Orchard's `tart-vms` slots, cores, memory, and
  Apple's 2-macOS-VMs-per-Mac limit), then wait for it to join Nomad (up to 10m) before adding
  another.
- **Swap:** when no worker has room, remove a VM of another elastic pool that has no waiting jobs,
  stays at or above its minimum, and has been idle for 2m. The new VM is created once that one is
  gone. At most one swap per tick, and 15m between swaps on one worker, so pools don't flap.
- **Scale down:** a VM above its pool's minimum that has had no job for 15m is removed, one per
  pool per tick. A VM with no ready Nomad node counts as idle from the end of its 10m boot grace
  (a node that went down under a job still counts as busy), so a VM that never joined can't keep
  its pool above the minimum.

A job never moves to a pool of another OS (docs/JOBS.md "A job runs on its pool's OS, or not at
all"), so a Linux job waiting is demand for Linux: a Linux pool scaled to zero comes back for it.
For example, one Linux and one macOS slot shared by two Macs:

```yaml
pools:
  - name: linux
    minPerWorker: 0
    maxPerWorker: 1
  - name: macos
    minPerWorker: 0
    maxPerWorker: 2
```

**`network: isolated`** uses Softnet with exactly `out @host` and `out 0.0.0.0/0` in the block
list and no allow rules. VM admission also rejects incompatible host-integration settings.
Guests cannot reach the internet, host, LAN, tailnet or control plane. Docker jobs additionally
use `--network none` and `--pull never`. The host drives the VM through Orchard; there is no job
credential-broker exception. Both OSes have one slot and dispose of the VM after the attempt.

**VM labels are a hard scheduler selector, not free-form tags.** Orchard's scheduler only ever
places a VM on a worker whose own labels are a *superset* of the VM's
(`internal/controller/scheduler` in the gm2211/orchard fork, `worker.Labels.Contains(vm.Labels)`).
So the VM labels grove sends are ONLY the `org.cirruslabs.orchard.worker-name` pin (which every
worker automatically satisfies for itself) plus whatever a pool's `labels:` map declares — and a
label in that map must also be present, with the same value, on any worker meant to run the pool
(`orchard worker run --labels k=v`), or that worker can never satisfy the selector and the pool's
VMs sit `pending` on it forever. This is why pool/host bookkeeping moved out of VM labels
entirely: `pool=<pool> host=<worker>` labels grove used to add had no matching worker labels by
default, so every VM stuck pending.

## Job model

A `JobRequest` names its kind, optional pool, repository/ref, script, non-secret environment,
timeout and resource needs. Production `grove serve` requires isolation.
all kinds require a configured isolated non-GPU pool, even when a shared pool is explicitly
named. Automatic placement considers compatible isolated pools only. Credentials, named secrets,
GPU requests, custom environments/toolchains and host Xcode requests are refused.

- `build`: fetch source on the control plane, run the script in an offline VM and collect artifacts.
- `agent`: offline work against a checkout; hosted API access from the guest is unavailable.
- `shell`: an offline command in a disposable VM, with no repository required.

All use `nomad/jobs/sandbox.nomad.hcl` under `grove-sealed-v1-<kind>-<pool>`, constrained to the
control-plane sandbox host. The versioned namespace is distinct from old shared job IDs.
Retries recheck admission and use the same sealed namespace; no shared fallback is permitted.
The server registers no shared jobs for production submissions.

Repository URLs must be canonical `https://github.com/<owner>/<repo>[.git]`. The control-plane
fetch pins a validated public destination, refuses redirects and performs no checkout there.
Private sourcing still requires an operator-armed credential and an authorized submitter;
the token never enters the guest. The checkout, tools and dependencies must support offline
execution. Logs, exit status and artifacts return through Orchard. See [docs/JOBS.md](docs/JOBS.md)
and [docs/OFFLINE.md](docs/OFFLINE.md).

## grove HTTP API (v1)

All under `/api/v1`, bind to the tailnet address. A caller authenticates with
`Authorization: Bearer <token>` (the operator token or a device credential), or sends no
`Authorization` header at all from a tailnet peer and is authenticated by its Tailscale identity:
`grove serve` asks the local tailscaled (`tailscale whois`) who owns the TCP peer address and
grants the scopes the tailnet policy file gives that node through the `github.com/gm2211/grove`
app capability, plus any `server.tailscale.grants` in config.yaml. Only the peer address is ever
trusted, never a header, and only Tailscale addresses are looked up. A presented token always
wins: a bad one is a 401 even from a granted peer. See `internal/tsauth` and docs/OPERATIONS.md
"Tailscale identity instead of tokens".

| Method | Path | Purpose |
|---|---|---|
| GET | `/fleet` | `{workers[], vms[], nodes[], fetchedAt, totals}` normalised: name, host, pool (vm entries only, derived — see above), arch, online, cordoned, capacity, running; `totals` is at-a-glance counts (workersOnline/Cordoned, vmsRunning, nodesReady/Draining, jobsRunning/Pending). A VM's `raw` never includes its startup/shutdown scripts — they embed pool setup commands and, until a VM is recreated, older secrets |
| POST | `/workers/{name}/update` · `/fleet/update` | operator-only: ask a worker (or every worker and the control plane) to update grove now; the worker installs only the latest verified release — docs/OPERATIONS.md "Updating workers from the control plane" |
| POST | `/workers/{name}/tailscale/update` · `/fleet/tailscale/update` | operator-only: ask a worker's Mac (or every one, and the control plane's machine) to update Tailscale now → `{worker, requested, version, latest, note}` per machine. `GET /fleet` shows each worker's `tailscale` (`variant`, `version`, `latest`, `updateAvailable`, `updateBlocked`, `updateState`, `updateResult`) and `controlPlaneTailscale`. The request names no version; the Mac's root helper installs Tailscale's signed pkg or upgrades Homebrew's — docs/OPERATIONS.md "Updating Tailscale from the control plane" |
| POST | `/vms/{name}/recycle` | drain (via Nomad) then delete; reconciler recreates |
| POST | `/workers/{name}/pause` · `/resume` | Orchard cordon, recorded as an operator reason. A paused worker's VMs drain and are deleted on the next reconcile tick. `resume` does not end a snooze (409) |
| POST · GET | `/workers/{name}/snooze` · `/wake` | timed pause that resumes by itself (`{for? , until? , now?, note?}`, at most 24h, default 2h) → `{worker, until, mode, reasons, requeued, leftRunning}`; GET reads it; `wake` → `{worker, resumed, stillPausedBecause}`. Operator, or a credential with scope `worker:snooze:<name>` for that worker only. Jobs queue (`pendingReason`, `queuedUntil`) instead of failing; see docs/OPERATIONS.md "Snoozing your own Mac" |
| GET | `/jobs` · `/jobs/{id}` | list / status. An operator sees every job; any other credential sees only the jobs it submitted (403 on someone else's). `request.env` keeps its keys but every value reads `[redacted]`, for every caller |
| POST | `/jobs` | JobRequest → `{id}`; JobRequest.idempotencyKey replays the existing job (no re-dispatch) instead of creating a new one; JobRequest.timeout is a duration string ("30m", "2h") or a number of *seconds* (never nanoseconds) — see `docs/JOBS.md` |
| GET | `/jobs/{id}/logs?follow=1` | same ownership rule as `/jobs/{id}`. SSE / chunked log stream; `Accept: application/x-ndjson` + `&sinceOffset=N` streams `{offset,ts,stream,line}` objects, resumable by offset |
| GET | `/jobs/{id}/artifacts/{path}` | streams one artifact from the control plane's artifact store; same ownership rule as `/jobs/{id}`. A path with a `.`/`..`/empty segment or a leading `/` (checked after URL-decoding) is a 400. Always served `Content-Disposition: attachment` + `X-Content-Type-Options: nosniff`, so a browser downloads it rather than rendering job output on grove's origin |
| DELETE | `/jobs/{id}` · POST `/jobs/{id}/cancel` | cancel (same operation, two spellings) |
| GET · POST · DELETE | `/access/devices` · `/access/devices/{id}` | operator-only: list device credentials / mint one (`{name, scopes}` → `{token, device}`; the raw token is returned only here, once) / revoke one |
| GET | `/compute` | every GPU a job can ask for: per GPU pool and worker, backend (`cuda`/`metal`), model, memory (unified on Apple silicon), `usableMemoryMiB`, online/paused, and each GPU pool's running/pending counts. Read scope; names no job. inventory only for current submissions; offline admission refuses GPU jobs — docs/GPU.md |
| GET | `/healthz` | `{ok, version, orchard, nomad, serverTime, features}`; orchard/nomad are "up" or "down"; `features` lists optional capabilities (`environment`: `JobRequest.environment` is enforced) |
| GET · PUT · DELETE | `/secrets` · `/secrets/{name}` | operator-only: list named job secrets (name, allow list, fingerprint, never the value) / set one (`{value, allow[]}`) / delete one. Jobs request them by name in JobRequest.secrets — see `docs/JOBS.md` |
| GET · POST | `/emergency/cutoff` | the kill switch. GET → the cutoff record (`engagedAt`, `by`, `reason`, `workers[]` with `restoredAt`, `engaged`). POST `{confirm: "CUT OFF", reason?}` revokes every node credential, ends their requests in flight, drops join requests, cancels every pending/running job, revokes VM Nomad tokens, drains VM nodes, pauses every worker and deletes every VM → a report of each step. Operator, or a credential with scope `emergency:cutoff` (that route only). A worker comes back only through `grove setup` on it and join approval — see docs/OPERATIONS.md "Emergency cutoff" |
| GET · PUT · DELETE | `/github/sourcing` | operator-only: read / arm / disarm the credential jobs use to clone PRIVATE repositories, with who may use it (`allow`) and a mandatory expiry. Off by default, never echoes the token — see `docs/JOBS.md` |

The same operations are exposed as MCP tools (`grove mcp`) so Claude Code / Codex can use the fleet
directly, and consumed by an agent orchestrator's `grove` executor.

## Fork of Orchard

`github.com/gm2211/orchard` (module path unchanged: `github.com/cirruslabs/orchard`; grove uses a
`replace` directive). Adds:

- `shutdown_script` + `shutdown_script_timeout_seconds` on VMs — run inside the guest before deletion, fail-open.
- `ttl_seconds` on VMs — controller deletes VMs older than TTL.

Both are generic and intended to be offered upstream.

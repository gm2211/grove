# grove — architecture

grove turns a handful of always-on machines you already own (Apple Silicon Macs, a Linux box) into a
private cloud for CI builds, deploys and coding-agent sessions. One CLI, one control plane, reachable
only over your Tailscale tailnet.

## The layering

```
                 ┌──────────────────────────────────────────────┐
  intent         │  agent orchestrator / Claude Code / Codex / CLI │
                 └──────────────┬───────────────────────────────┘
                                │ HTTP (grove API)  /  MCP (stdio)
                 ┌──────────────▼───────────────────────────────┐
  control plane  │  grove server  — aggregates + dispatches       │
                 │   • fleet reconciler (desired VMs → Orchard)   │
                 │   • job dispatch   (JobRequest → Nomad)        │
                 │   • embedded web UI                            │
                 └───────┬──────────────────────────┬───────────┘
                         │ Orchard REST              │ Nomad HTTP
  machines       ┌───────▼────────┐          ┌──────▼─────────┐
                 │ Orchard        │          │ Nomad server    │
                 │ controller     │          │ (job scheduler) │
                 └───────┬────────┘          └──────▲─────────┘
                         │ workers dial out          │ clients dial out
                 ┌───────▼──────────────────────────┴───────────┐
  each Mac       │ Orchard worker  →  tart                        │
                 │   ├─ Linux VM   { nomad client, docker }  ← jobs packed as containers
                 │   └─ macOS VM   { nomad client, xcode  }  ← jobs packed as processes
                 └────────────────────────────────────────────────┘
```

Three separate responsibilities, three separate systems, and the seams are deliberate:

| Layer | Owns | Never knows about |
|---|---|---|
| **Orchard** (our fork) | VM lifecycle: create, place, restart, TTL, delete | jobs, Nomad |
| **Nomad** | job scheduling *inside* VMs: placement, packing, queueing, retries, logs | VMs, Tart, Orchard |
| **grove** | desired fleet state, job submission API, UI, install | — it's the only layer that sees both |

Why not Kubernetes: there is no macOS container runtime and no upstream macOS kubelet; every
"Mac as k8s node" option is a third-party virtual-kubelet. Nomad's client runs natively in both Linux
and macOS guests, so one job scheduler covers the whole fleet.

Why VMs *and* a job scheduler: the VM is the isolation boundary protecting the host OS; the Nomad client
inside it packs many jobs per VM. One VM per job would cap macOS at 2 concurrent jobs per Mac
(Apple's Virtualization.framework limit on macOS guests — Linux guests are uncapped).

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
until grove can resolve them.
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

Nothing long-lived is cleaned, only replaced:

1. Every worker VM has an Orchard **TTL** (fork feature) — e.g. 12h.
2. 2 hours before it expires (half the TTL, if shorter), grove replaces the VM as soon as it is
   idle, draining its Nomad node from the control plane while it isn't (the VM's own Nomad token is
   read-only). At the TTL, the backstop, Orchard deletes a VM still there via the normal
   path, which runs the VM's **ShutdownScript** (fork feature) *inside the guest*. The script does
   not wait for jobs (and must not: Orchard's worker runs it inside its sync loop), so one still
   running at the TTL is cut off. Orchard never learns Nomad exists. Every reconciler tick also takes a roll call of Nomad's nodes against
   Orchard's VMs and drains any node no VM accounts for (docs/OPERATIONS.md).
3. grove's fleet reconciler recreates the VM it deleted, or notices it is gone and recreates it from the (freshly pulled) image.

**A VM is not replaced or removed under a job**: one that no longer matches `fleet.yaml` (a new
image, a changed size), one no longer wanted (a paused or snoozed Mac, a smaller pool) and one
nearing its TTL. An idle one goes on the next tick. A busy one is drained, so nothing new lands on
it, and goes on the first tick that sees it idle; Nomad stops what is still running 2 hours
after the drain. The control plane does this waiting (`internal/fleet/replace.go`). A failed or
boot-looping VM does not wait, nor one deleted for safety or of a Mac grove no longer sees; a
disconnected one waits 2 minutes, and changing the spec back (or resuming the Mac) makes the drained
node take jobs again. It needs Nomad over mutual TLS with a token.

**No VM joins the tailnet.** A shared VM's Nomad client dials the control plane's RPC address
(resolved to an IP by the control plane, since guests use public DNS) through its host Mac's NAT;
the startup script turns the image's Tailscale off, and no tailnet key goes into a VM spec.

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
    network: isolated        # Softnet, host blocked: jobs reach only the public internet (see below)
  - name: macos
    image: ghcr.io/gm2211/grove-macos-worker:latest
    perWorker: 1
    cpu: 4
    memory: 8192
    ttl: 12h
```

A shared Linux pool may add `environments: {allow: [...]}`: the repositories (exact, or a prefix
ending in `/`, each with an explicit registry host) a `build` job's `environment.image` may come
from. Without it the pool accepts no environment; `fleet.Load` refuses it on the `macos` pool and
on sealed pools. See "Job model" below.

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

**Elastic pools.** `maxPerWorker` (with an optional `minPerWorker`, default 0) replaces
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

**`network`** is `shared` (the default: Tart's NAT, so a guest reaches whatever its host Mac
reaches, LAN and tailnet included) or `isolated`. On a shared pool only the guest's own Nomad
client uses that reach: a firewall in the guest (`homeFenceScript`, DOCKER-USER on
Linux, a pf anchor on the job user on macOS) gives jobs the public internet and nothing at home,
no private, tailnet or link-local address, with no opt-out. The one exception is TCP to the DHCP
default gateway's port 3128 (`broker.Port`), the host Mac's credential broker, which listens
only there; nothing else on the host is reachable. That includes DNS: the guest's
DHCP resolver is its host Mac, so job containers get public resolvers (`dns_servers` in
`nomad/jobs`) and a macOS guest resolves through them VM-wide. No job gets the VM's docker socket,
which would give it root on the guest and a way around the fence. An isolated (sealed) pool's VMs run on Softnet
with the host blocked (`netSoftnet` + `netSoftnetBlock: ["out @host"]`), use public DNS, keep job
containers behind an in-guest fence, and run neither Nomad nor Tailscale: they reach the public
internet and nothing at home, not even the broker (Softnet's rules have no ports, so the host is
blocked whole). Their jobs are placed on the control plane instead, on its
sandbox-host Nomad client (a second agent beside the server; node meta `grove_sandbox_host`,
raw_exec), where `grove sandbox run`
(`internal/sandbox`) drives each one in a sealed VM from outside through Orchard exec: push the
checkout in, run it in a fresh container, follow its logs, poll it, pull its artifacts out. A
macOS guest has no container runtime: there the job runs as the unprivileged job user in a fresh
run directory, and the VM serves that one job only (the runner deletes it afterwards and the
reconciler recreates it from the image). Setup: docs/OPERATIONS.md "Isolating a pool's network".
`offline` is a sealed pool that reaches nothing at all, not even the public internet: Softnet also
blocks `out 0.0.0.0/0`, and a macOS guest's job user reaches only its loopback. It is what private
jobs run in (docs/PRIVATE-JOBS.md).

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

A **JobRequest** is self-contained: which pool, what repo+ref to fetch, what script to run, which env
and secrets to inject, timeout (a duration string like `"30m"`/`"2h"`, or a number of *seconds* —
never nanoseconds; see `docs/JOBS.md` "JobRequest.timeout wire format"). grove maps it onto a
**parameterized Nomad job** (`nomad job dispatch`)
constrained to `meta.pool`. Kinds:

- `build` — clone `repo@ref`, run `script`, exit code = job status. On a sealed pool the control
  plane also copies `./artifacts/**` out of the VM into the artifact store: a directory on the
  control plane's disk (`artifacts.dir`, default `~/.local/state/grove/artifacts`) that only
  `grove serve` and `grove sandbox run` touch — no service, port or credential. Shared pools don't
  collect artifacts (their VMs have no way to write to that directory).
- `agent` — long-running Claude Code / Codex session against a checkout; reconnectable logs.
- `shell` — run an arbitrary command (what `grove exec` and the MCP `grove_run` tool use).

Secrets never go into images: named job secrets arrive in the job's Nomad dispatch payload at dispatch time (docs/JOBS.md "The dispatch payload").

A `build` job may also carry `environment: {image}`, the image its script runs in. The control
plane picks the image; the caller only requests it: the reference must be pinned by digest
(`<registry>/<repository>@sha256:<64 hex>`, explicit registry; a `:<tag>` is resolved to its digest
by the control plane at submit, or refused) and allowed by its pool's
`environments.allow`, or `Submit` answers 400. grove delivers it as Nomad meta `task_image`
(always set on a build: the environment image, else the pool's `runnerImage`), which build.nomad.hcl
interpolates into the `main` task's docker `image`. The clone-token-holding `source` task stays on
the pool's runner image. No job falls back to a pool of another OS. `docs/JOBS.md` →
"Job environments".

Cloning a **private** repository needs a credential, and grove has none until an operator arms one
through the control plane (`grove github enable`, `PUT /api/v1/github/sourcing`). While it is
armed, the server injects it into the dispatch of a build/agent job whose repo URL is in scope and
whose submitter is an operator or on the credential's allow list (a dispatch credential alone is
not enough: every worker Mac has one); disarming it, or its TTL lapsing (it always has one), wipes
it. See `docs/JOBS.md` → "Private repositories".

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
| POST | `/workers/{name}/pause` · `/resume` | Orchard cordon, recorded as an operator reason. A paused worker's VMs drain and are deleted on the next reconcile tick, a busy one once its job is done. `resume` does not end a snooze (409) |
| POST · GET | `/workers/{name}/snooze` · `/wake` | timed pause that resumes by itself (`{for? , until? , now?, note?}`, at most 24h, default 2h) → `{worker, until, mode, reasons, requeued, leftRunning}`; GET reads it; `wake` → `{worker, resumed, stillPausedBecause}`. Operator, or a credential with scope `worker:snooze:<name>` for that worker only. Jobs queue (`pendingReason`, `queuedUntil`) instead of failing; see docs/OPERATIONS.md "Snoozing your own Mac" |
| GET | `/jobs` · `/jobs/{id}` | list / status. An operator sees every job; any other credential sees only the jobs it submitted (403 on someone else's). `request.env` keeps its keys but every value reads `[redacted]`, for every caller |
| POST | `/jobs` | JobRequest → `{id}`; JobRequest.idempotencyKey replays the existing job (no re-dispatch) instead of creating a new one; JobRequest.timeout is a duration string ("30m", "2h") or a number of *seconds* (never nanoseconds) — see `docs/JOBS.md` |
| GET | `/jobs/{id}/logs?follow=1` | same ownership rule as `/jobs/{id}`. SSE / chunked log stream; `Accept: application/x-ndjson` + `&sinceOffset=N` streams `{offset,ts,stream,line}` objects, resumable by offset |
| GET | `/jobs/{id}/artifacts/{path}` | streams one artifact from the control plane's artifact store; same ownership rule as `/jobs/{id}`. A path with a `.`/`..`/empty segment or a leading `/` (checked after URL-decoding) is a 400. Always served `Content-Disposition: attachment` + `X-Content-Type-Options: nosniff`, so a browser downloads it rather than rendering job output on grove's origin |
| DELETE | `/jobs/{id}` · POST `/jobs/{id}/cancel` | cancel (same operation, two spellings) |
| GET · POST · DELETE | `/access/devices` · `/access/devices/{id}` | operator-only: list device credentials / mint one (`{name, scopes}` → `{token, device}`; the raw token is returned only here, once) / revoke one |
| GET | `/compute` | every GPU a job can ask for: per GPU pool and worker, backend (`cuda`/`metal`), model, memory (unified on Apple silicon), `usableMemoryMiB`, online/paused, and each GPU pool's running/pending counts. Read scope; names no job. `JobRequest.gpu {backend, minMemoryGiB, prefer}` places a job by it — docs/GPU.md |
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

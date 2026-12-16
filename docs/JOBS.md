> **Output quarantine:** All job logs and artifacts are disabled, including historical
> jobs, for every pool and job kind. There is no caller, environment, or configuration
> opt-in. The descriptions of streaming and downloads below describe retired behavior.
>
> Sealed Linux containers use Docker's `none` logging driver; sealed macOS processes
> send stdout/stderr to `/dev/null`. Runners never fetch job logs or artifacts. Shared
> build, agent and shell task launchers also discard output. The dispatch service refuses log
> reads and artifact enumeration/collection; HTTP log and artifact routes return 403
> before consulting a job or backing store. CLI/MCP clients receive this refusal, and
> the UI displays the quarantine policy instead of requesting output.
>
> Job status and exit codes remain visible. Free-form failure/pending messages,
> runtime metadata, artifact names and attempt/eviction reasons are withheld, including
> from old persisted records. Typed attempt placement and outcome fields remain for
> health monitoring. Existing stored files are not deleted by this policy; retention
> still applies. This prevents arbitrary output from becoming a secret exfiltration
> channel; it does not claim to remove timing or exit-status channels.

# grove — the job dispatch contract

This is the contract between a `JobRequest` (`internal/dispatch/dispatch.go`) and the parameterized
Nomad jobs it gets mapped onto (`nomad/jobs/*.nomad.hcl`). Read this if you're implementing
`internal/dispatch`'s `Service.Submit`, building a `grove` executor for an agent orchestrator, or
writing a script
meant to run as a grove job (CI builds, agent sessions, `grove exec`).

## Current production contract

`grove serve` requires isolation for **every** kind. Jobs run offline in
isolated non-GPU pools, one attempt per disposable Linux or macOS VM. Explicitly naming a shared
pool does not opt out. Omitted pools consider compatible isolated pools only; retries cannot
fall back to shared execution or old shared Nomad templates.

Requests for broker credentials, named secrets, GPUs, custom job environments/toolchains or
host Xcode sharing are refused. Required tools, dependencies and the Linux runner image must be
preloaded in the VM image. Agent jobs cannot call hosted APIs from the guest.

The guest policy is the exact Softnet block list `out @host`, `out 0.0.0.0/0`, with no allow
rules, plus admission checks on the VM's host-integration settings. Linux containers also use
`--network none` and `--pull never`. There is no internet, host, LAN, tailnet or control-plane
access from a job. Orchard carries source, scripts, logs and artifacts from outside the guest.

See [OFFLINE.md](OFFLINE.md) for rollout and verification. Offline tests and these requirements
do not prove the state of a deployed worker. Sections marked **legacy** retain details for old
records and templates; they do not enable those execution paths on the current server.

## The three kinds

| `JobRequest.Kind` | Nomad job | Clones `repo@ref`? | Uploads artifacts? | Notes |
|---|---|:---:|:---:|---|
| `build` | `grove-sealed-v1-build-<pool>` | yes | `./artifacts/**` | Offline script against a checkout. |
| `agent` | `grove-sealed-v1-agent-<pool>` | yes | no | Offline agent/tool work; no hosted API access. |
| `shell` | `grove-sealed-v1-shell-<pool>` | no | no | Offline command in a disposable VM. |

The server renders `nomad/jobs/sandbox.nomad.hcl` for each eligible kind/pool. These versioned
IDs are distinct from `grove-<kind>-<pool>` shared templates that may remain in an old Nomad
installation. Production registration excludes shared pools. The dispatch service also rejects shared and unknown pools by default.

## `JobRequest.timeout` wire format

`timeout` is a `dispatch.Duration` (`internal/dispatch/duration.go`), not a raw `time.Duration` —
so it is never sent or received as nanoseconds. On the wire it is one of:

- a JSON **string** parsed by Go's `time.ParseDuration`: `"30m"`, `"2h"`, `"90s"`, `"1h30m"`; or
- a JSON **number** (integer or float), interpreted as **seconds** — `120` means 120 seconds, not
  120 nanoseconds, no matter how large or "nanosecond-looking" the number is.

Anything else (bool, object, array) is a 400. A completed `Job.request.timeout` read back from
`GET /jobs/{id}` is always the string form (e.g. `"2m0s"`). `Submit` rejects `0 < timeout < 1s`
with 400 `timeout must be at least 1s (send a duration string like "30m" or a number of seconds)`
— a timeout that small is almost certainly a caller sending the wrong unit, and `run.sh`'s
`timeout $T` would otherwise kill the job before it starts.

This exists because a caller once sent `"timeout": 120000` meaning milliseconds; decoded as raw
nanoseconds that's 120µs, which `FormatFloat`'d down to `"0"` seconds of `meta["timeout_seconds"]`
and killed the job instantly (exit 124). Nobody should have to know grove's wire format uses
nanoseconds — now it can't, because it doesn't.

## `JobRequest` → dispatch meta

Current jobs use the sandbox template and the restricted request fields above. The mappings
below also document legacy shared templates; image/toolchain overrides and named-secret or
broker-credential payloads are not accepted by the production server.

`Service.Submit` should map a `JobRequest` onto `nomad job dispatch` roughly as:

```go
meta := map[string]string{
    "requester": req.Requester, // required
}
if req.Repo != "" { meta["repo"] = req.Repo }
if req.Ref != ""  { meta["ref"] = req.Ref }
if t := req.Timeout.Duration(); t > 0 { meta["timeout_seconds"] = strconv.Itoa(int(t.Seconds())) }
if len(req.Env) > 0 {
    b, _ := json.Marshal(req.Env)
    meta["env_json"] = string(b)
}
if len(req.Meta) > 0 {
    b, _ := json.Marshal(req.Meta)
    meta["grove_meta_json"] = string(b) // round-tripped, not consumed by run.sh — caller's task ids etc.
}
// artifact_prefix: server-assigned, e.g. the Job.ID, so build artifacts land at a predictable
// path grove can later present as Artifact.URL.
meta["artifact_prefix"] = jobID
// build only: the image the main task runs in. Chosen here and nowhere else: the validated
// req.Environment.Image, else the pool's runnerImage. Never copied from req.Meta (which rides in
// grove_meta_json) and always set, so the template fails closed if it is ever missing.
meta["task_image"] = taskImage
// build/agent: "grove-payload/1\n" + cloneToken + "\n" + req.Script (only the source task reads
// it); shell: req.Script. A job that names secrets: "grove-payload/2\n" + cloneToken + "\n" +
// base64(JSON of the secrets) + "\n" + req.Script. See "The dispatch payload" below.
payload, err := encodePayload(req.Kind, Payload{CloneToken: cloneToken, Secrets: secrets, Script: req.Script})
client.Dispatch(ctx, "grove-"+string(req.Kind)+"-"+req.Pool, meta, payload)
```

`req.Secrets` names operator-set secrets (`internal/secrets`, `grove secret set`). The API checks
each name against the secret's grants before `Submit` (an operator may name any secret; anyone
else only one whose `allow` list holds its principal id or one of its Tailscale tags, and a missing
secret and an ungranted one get the same 403). `Submit` then resolves the values and puts them
into the dispatch **payload**, never `env_json` or any other dispatch meta (see "The dispatch
payload" below); the job gets each exported under its own name, so a rotated secret reaches the
next job with no re-registration. A name that is also an `env` key, a name given twice, or a name
that isn't a shell variable name is a 400. The values exist only in that dispatch: the stored job
and every `Job` the API returns keep the names, never the values.

### The dispatch payload (including legacy formats)

Dispatch meta is in the environment of **every** task of a job (on macOS that includes the root
`source`, `prepare` and `cleanup` tasks), so nothing secret travels there. The payload reaches
only a task that declares `dispatch_payload`, and has three forms (`internal/dispatch/payload.go`):

| payload | sent for |
|---|---|
| `<script>` | a shell job that names no secret |
| `grove-payload/1\n<token>\n<script>` | a build or agent job that names no secret |
| `grove-payload/2\n<token>\n<secrets>\n<script>` | any job that names a secret |

`<token>` is the armed clone credential or an empty line (always empty for a shell job): on a
shared pool a broker placeholder (`gph1_…`) for it, on a sealed pool or for a host the broker
doesn't serve the token itself (see [Private repositories](#private-repositories)). `<secrets>` is
one line: standard base64 of a JSON object of name to value, so a value may hold any text,
newlines and quotes included. Version 2 is sent only when a job names a secret; everything else is
dispatched exactly as before version 2 existed. A shell script may not start with
`grove-payload/` (400).

**Legacy named-secret delivery** (current submissions refuse named secrets):

- **build, agent (shared pools).** Only the `source` prestart task receives the payload. It keeps
  the secrets line in a shell variable (never exported, so git and the toolchain installer don't
  inherit it) and, as its last step and only if the job will run, writes it to
  `${NOMAD_ALLOC_DIR}/data/grove/secrets`: mode 0400, created exclusively, and on macOS handed to
  `_grovejob` with the rest of the job's state directory. `main`'s `run.sh` decodes it, exports
  each name (`jq` `@sh`, the same quoting as `env_json`), deletes the file, and only then runs the
  caller's script. A file it can't read or delete ends the job with exit 1.
- **shell (shared pools).** `main` is the only task with the payload. `run.sh` exports the secrets
  from the frame and runs the script from a copy without it (a temp file; `$0` is that copy), then
  removes the payload file. A frame it can't read ends the job with exit 1. The macOS `prepare`
  and `cleanup` tasks never see the payload.
- **legacy sealed pools.** Before offline-only admission, `grove sandbox run` read and deleted
  the payload file. Named secrets entered the sealed VM only inside
  the bundle streamed over Orchard exec (`env.sh`), never argv, a log or a file on the control
  plane.
- A named secret called `GH_TOKEN` or `GIT_TOKEN` still serves the clone when no token is armed,
  as an `env` entry of that name does.

Limits and caveats:

- Nomad refuses a dispatch payload over 16 KiB. `Submit` checks the script and the encoded secrets
  together and rejects the job with a 400 naming the limit (base64 makes a secret a third larger).
  A secret may be up to 64 KiB in the store, but one that large can't be dispatched: keep the
  values a job names well under the limit.
- The dispatched job spec holds the payload, so anything that can read Nomad's job API can read
  it while the job exists, as for the clone token below. Keep Nomad's ACLs on. What changed is
  that the values are no longer in every task's environment or in the job's meta.
- On a shared macOS pool, jobs running at the same time share one user (see "Jobs sharing a macOS
  VM"); the secrets file is no better protected from them than the job's environment is.

**Legacy payload-v2 migration (not the offline rollout).** Current worker/image upgrades are
required as described in [OFFLINE.md](OFFLINE.md). The older migration below changed only payload
encoding: `grove serve` registers the templates it dispatches to, so the two change together:
upgrade the control plane and restart `grove serve`; workers need nothing. A job dispatched before
the upgrade runs from the job spec it was dispatched with and still reads its secrets from
`env_json`. If such a job is redispatched afterwards (an eviction, a fallback), its named secrets
are moved out of `env_json` into a version 2 payload first, so nothing the new control plane
dispatches carries a secret in meta. Going back to an older grove: let jobs that name secrets
finish first. An older template takes a version 2 payload for the script itself, which fails on
its first line (exit 127) without running anything.

`env` values go to Nomad with the dispatch and nowhere else: the stored job, and every `Job` the
API returns, keeps each key with the value `[redacted]`.

### Legacy broker credentials

Production admission rejects this field, disables credential updates and serves no job broker
entries. The following describes older shared submissions.

`req.Credentials` are real tokens the submitter hands grove for this one job, which the job never
sees (see docs/OPERATIONS.md "The credential broker"):

```json
"credentials": [
  {"kind": "github",    "env": "GH_TOKEN",                "token": "ghs_…"},
  {"kind": "anthropic", "env": "CLAUDE_CODE_OAUTH_TOKEN", "token": "sk-ant-oat01-…"}
]
```

`Submit` mints a placeholder (`gph1_…`) for each and puts the placeholder in `env_json` under
`env`. The token stays in the control plane's memory, where the broker on the worker the job lands
on pulls it. `kind` is `github`, `anthropic`, `openai`, `ghcr` (ghcr.io), `terraform` (app.terraform.io), `render`
(api.render.com), `cloudflare` (api.cloudflare.com) or `google` (aicode.googleapis.com,
cloudcode-pa.googleapis.com and daily-cloudcode-pa.googleapis.com: an OAuth access token for
Google's Antigravity CLI, `agy`) and fixes the hosts the token can reach. A `google` token is never
sent to oauth2.googleapis.com, so give the job's `agy` a sign-in that does not expire and refresh
the real token yourself with `PUT /jobs/{id}/credentials`. `GET /healthz` lists
`credential:google` in `features` on a grove that knows the kind.
The stored job and the API keep `kind` and `env` only. Credentials are refused on a sealed pool,
whose VMs can't reach a broker, and a job with credentials never falls back onto one. An unknown
kind, an `env` that is also an `env` key or named secret, a name given twice, more than 8, or a
token that isn't printable ASCII without spaces is a 400.

A `ghcr` token for pushing or pulling images: GHCR's registry token is the base64 of the GitHub
token, so the broker masks it in GHCR's `/token` answer and a normal `docker login`/`crane auth
login` gets a useless bearer. Give the client the base64 of the placeholder as its registry token
instead (crane and docker read `"registrytoken"` from `config.json`), for example
`{"auths":{"ghcr.io":{"registrytoken":"<base64 of $GHCR_TOKEN>"}}}`. The broker swaps a Bearer
credential that decodes to exactly one placeholder, and only on the way to the kind's own hosts.

Tokens expire, and a control-plane restart forgets them. The submitter puts fresh ones behind the
same placeholders with `PUT /api/v1/jobs/{id}/credentials` (the submitting device or an
operator; 404 for an unknown job, 409 once it has ended):

```json
{"credentials": [{"env": "GH_TOKEN", "token": "ghs_…new"}]}
```

## Where a job runs

`pool` is optional. `Submit` chooses only compatible isolated non-GPU pools, preferring macOS
and then sorting by name within an OS. Resource limits still apply. No compatible pool means
an admission error; shared capacity is never an automatic fallback. A caller may name an
isolated pool to require its OS. Production also refuses an explicitly named shared or unknown
pool, for every kind. The stored job records the selected pool.

## A job runs on its pool's OS, or not at all

A job submitted to a Linux pool runs on a Linux VM; one submitted to `macos` runs on macOS. grove
never moves a job to a pool of the other OS: a Linux job that "succeeds" on macOS (printing
`Darwin`) hides that its pool had no VM, and a script that needs docker, apt-get or ELF binaries
would fail there anyway.

- **A pool with no VM yet waits for one.** An elastic pool scaled to zero (`minPerWorker: 0`)
  counts the job as demand 30 seconds after submit and starts a VM for it on a Mac that has room
  (or in place of an idle VM of another elastic pool); the job runs once that VM joins. It waits
  up to the pending timeout (30 minutes).
- **It fails loudly when no VM can come.** When no Mac can host the pool (none online, unpaused,
  matching its `workerSelector` and able to get its image), every one is paused, enrolment fails or
  its VMs boot-loop, the job fails after 3 minutes with `failureReason` saying which.
- **No isolation downgrade.** Production placement, fallback and redispatch reject shared or
  unknown pools. Old shared jobs cannot be retried onto a shared template, including a Nomad
  replacement after loss. Any supported move must preserve the OS, isolation and job capabilities.
  `pinPool` keeps the job in its selected pool. Legacy shared fallback behavior is not available
  to current submissions.

## GPUs and host Xcode

Production submissions cannot request a GPU or run in a GPU pool. `GET /compute` and
`grove compute` remain inventory views; automatic GPU placement is not available.

`hostXcode` sharing and `JobRequest.xcode` are refused for isolated jobs. A macOS VM image may
contain its own offline toolchain; it cannot mount the host's Xcode. Retained [GPU.md](GPU.md)
and shared-Xcode examples describe legacy execution, not a production opt-out.

## Per-job resource sizing

Every `nomad/jobs/*.nomad.hcl` template's `resources { cpu = ...; memory = ... }` block is rendered
from `dispatch.PoolConfig.CPU`/`Memory` (MHz / MiB), which `internal/cli/serve.go`'s `poolConfigs`
populates from `fleet.yaml`'s `pools[].jobCPU`/`jobMemory` (`fleet.Pool.JobCPUOrDefault()`/
`JobMemoryOrDefault()`, falling back to 500 MHz / 1024 MiB when unset) — see `EnsureJobs`
(`internal/dispatch/nomadjobs.go`). This sizes every `build`/`agent`/`shell` job dispatched
against that pool identically; a pool built without a `PoolConfig` at all (some tests, or a
`grove serve` that couldn't load a fleet spec) leaves every job at the templates' own hardcoded
fallback (2000 MHz / 4096 MiB).

**These are pool-level, not per-dispatch, and that's a real limitation.** `JobRequest.Resources`
(`{cpu, memory}`) *looks* like it should let one dispatch request more or less than another, but
Nomad has no dispatch-time equivalent of "override this parameterized job's `resources` block for
just this run" — a job's `resources` is fixed at *registration* time (`nomad job dispatch` only
supplies meta + payload, never a resources override), and there's no per-dispatch job update API
either. So today, `JobRequest.Resources` is **validated only**: `Service.Submit`
(`internal/dispatch/service.go`) rejects a hint that exceeds the target pool's configured CPU/
Memory defaults with a 400 (`dispatch: requested cpu=...MHz exceeds pool "..."'s job default
...`), via `Options.Pools` (the same `[]PoolConfig` `internal/cli/serve.go` also hands to
`EnsureJobs`). A hint within budget is otherwise a no-op — the dispatched job runs at the pool's
one fixed size regardless of what `Resources` says. (Fallback does check it: a job doesn't move to
a pool whose per-job size is smaller than its hint.) A pool the service has no config for at all
(`Options.Pools` didn't mention it) accepts any hint without validating it, since there's nothing
to check it against.

Real per-dispatch sizing would need either per-size parameterized jobs (`grove-shell-macos-small`/
`-large`, ...) or a Nomad feature that doesn't exist yet; either is future work, not something a
`Resources` field can paper over today.

## Logs and the "no allocation yet" race

`GET /api/v1/jobs/{id}/logs` (and its NDJSON mode) has to cope with the gap between "job
submitted" and "Nomad actually placed an allocation" — `dispatch.Service.Get`/`List` show the job
as `pending` the whole time, but there is nothing to stream logs from yet. `Service.Logs`/
`LogLines` treat that gap differently depending on `follow`:

- **`follow=false`** (a one-shot `grove logs <id>`) does a single check; if there's still no
  allocation it returns `dispatch.ErrNoAllocationYet` immediately, which the HTTP handler turns
  into **`200` with an empty body and an `X-Grove-Job-Status: pending` header** — not a `502`, since
  "no output yet" is a legitimate state for a pending job. `apiclient.Client.JobLogs` retries this
  a handful of times with a short backoff before giving up and handing the (still-empty) response
  back to the caller, so `grove logs <id>` run moments after `grove dispatch` usually just works
  rather than requiring the caller to poll by hand.
- **`follow=true`** (`grove dispatch --follow` / `grove logs --follow`) instead *waits*: it polls
  Nomad roughly once a second until an allocation appears, the job reaches a terminal status, or a
  deadline passes, then streams normally. The HTTP handler bounds that wait with a context
  deadline — `?wait=<duration>` on the request (`time.ParseDuration` syntax, e.g. `?wait=2m`),
  defaulting to 10 minutes — so a job that Nomad can't place at all (no capacity, no matching pool)
  doesn't hold the connection open forever; if the deadline elapses without an allocation, the
  handler falls back to the same `200`/empty/`pending` response as the non-follow case.

This is the fix for a real bug: `grove dispatch --follow` used to 502 immediately with `job <id>
has no allocation yet` the moment the job was still `pending`, which is the common case for the
first second or two after submission (and much longer on a macOS pool waiting on a Tart VM to
boot) — every `--follow` invocation would race the scheduler and usually lose.

## Private repositories

Current source retrieval accepts only canonical `https://github.com/<owner>/<repo>[.git]`
URLs. It runs on the control plane, pins a validated public destination for the connection and
refuses redirects. The clone token is never copied into the guest. Private-source authorization
remains required; broker-based sourcing descriptions below are legacy shared-pool behavior.

A `build`/`agent` job clones `repo@ref` with whatever credentials the allocation has, which by
default is none: **public repositories only**. Cloning a private one requires an operator to arm a
GitHub credential on the control plane first. It is off on a fresh install, there is no
config.yaml key or environment variable that turns it on, and nothing is armed by simply having a
token on the machine.

```
# arm it (the token comes from $GH_TOKEN, or pipe it in with --token-stdin — never argv)
grove github enable --repo gm2211/grove --allow tag:argos --ttl 4h
grove github status
grove github disable          # wipes the stored token
```

Same thing from the UI (Settings → "Private repository sourcing") or the API:

```
GET    /api/v1/github/sourcing   → {enabled, hosts, repos, allow, tokenFingerprint, expiresAt, …}
PUT    /api/v1/github/sourcing   ← {token, repos, hosts?, allow?, ttl?}
DELETE /api/v1/github/sourcing
```

`ttl` defaults to 24h and may be at most 720h: an armed credential always expires. `allow` is who,
besides an operator, may submit a job that clones with it.

All three need the **operator** credential, reads included — the status names the repositories the
control plane is currently willing to clone privately.

While it is armed, `internal/dispatch`'s `Submit` asks the store about each build/agent job's
`repo` and submitter and, when both are in scope, gives that dispatch's payload, which only the
job's `source` prestart task receives, the credential for the clone. On a shared pool that is a
placeholder, not the token: the token stays in the control plane's broker registry as the job's
`github` credential, and the worker's credential broker swaps it in on the way to github.com, so
the token never enters the VM. The source task sends the clone through the broker (trusting its
CA), and fails it, saying why, on a VM that has no broker. A sealed pool, whose VMs can't reach a
broker, and a host the broker doesn't serve (GitHub Enterprise) still get the token itself in the
payload. What is in scope:

- **submitters** — an operator, or a principal on the `allow` list: a device credential's id, a
  Tailscale identity's `tailscale:<stable id>`, or a Tailscale tag (`tag:argos`), the syntax named
  secrets use. An empty list is operators only. The submitter is the principal the API
  authenticated, never anything in the request body. A job from anyone else is dispatched with no
  token and fails at `git clone` like any private repository with nothing armed; the response is
  the same, so it says nothing about what is armed. A dispatch credential is deliberately not
  enough: every worker Mac has one, and a worker Mac can read the token out of a VM it hosts.
  (A job moved to a fallback pool or dispatched again after an eviction reuses the payload its
  first dispatch was given; the question is asked once, at submit.)
- **hosts** — `github.com` unless you passed `--host` (for GitHub Enterprise).
- **repos** — exactly the ones you passed with `--repo` (required); `owner/*` covers one owner.
  A credential armed by an older grove with no repos named covers nothing until re-armed.
- **`https://` URLs only.** A token does nothing for `git@github.com:owner/repo.git`, so an SSH
  remote is never given one. Use the HTTPS clone URL for private repos.
- **the caller's own token wins.** A job that already sets `GH_TOKEN` or `GIT_TOKEN` in its `env`
  keeps its value, and the source task clones with it; the armed credential only fills a gap.

Where the token does and doesn't go:

- It goes into that one job's Nomad **dispatch payload**, and into the control plane's own
  `github.json` (mode 0600, beside `devices.json`). Never `env_json` or any dispatch meta: Nomad
  exports those to every task, including the one running the caller's script.
- **Legacy shared allocation:** only the `source` prestart task gets the payload. It closes its own task
  directory (0700), hands the token to git through its environment and an inline credential
  helper (never argv, never a config file, never the checkout's `.git/config`), and deletes the
  payload before `main` starts. The helper is set only for the repo URL's own host
  (`credential.https://<host>.helper`), so git never offers the token to another host (a
  submodule, a redirect); a URL whose host isn't a plain `name[:port]` (userinfo such as
  `https://user@host/…`, brackets) is refused with exit 2 when there is a token to protect. `main` runs the caller's script with no path to it; on macOS it
  also runs as the unprivileged `_grovejob` account, so root-owned files stay out of reach.
- It is never written to the job history, never part of `GET /jobs/{id}` (the job carries only
  `repoCredentialUsed: true`), and never returned by the sourcing API, which reports a SHA-256
  `tokenFingerprint` instead.
- **Caveat:** the dispatched job spec still holds the payload, so anything that can read Nomad's
  job API can read the token while the job exists. Keep Nomad ACLs on (the installer's default; workers' client APIs
  bind 127.0.0.1 and enforce ACLs, so an anonymous request from inside a job is refused). Scope the token
  narrowly (a fine-grained, read-only token limited to the repos you named), keep `--ttl` short,
  `--allow` only the orchestrator that needs it, and disable it when the run is done. A GitHub App
  installation token minted per job would shrink this further; grove doesn't do that yet.

`--ttl` is the reason this is "on demand" rather than a switch you forget: the credential
auto-disarms and is wiped from disk the first time anything touches the store after it lapses.
With no TTL it stays armed until `grove github disable`.

## What runs inside the allocation

**Legacy shared-template reference.** Current allocations run the sandbox driver on the control
plane; see “Sealed pools” below. No production job executes through these shared templates.

1. Nomad places the allocation on a node whose `meta.pool` (set in the image's `grove-meta.hcl`,
   see docs/IMAGES.md) matches the job's constraint.
2. shell: the dispatch payload (`req.Script`, framed when the job names secrets) is written to
   `${NOMAD_TASK_DIR}/script.sh`.
   build/agent: a `source` prestart task receives the payload instead, writes the script to
   `${NOMAD_ALLOC_DIR}/data/grove/script.sh`, runs `git clone --depth 50 -- $repo` into
   `${NOMAD_ALLOC_DIR}/data/grove/work` and `git checkout $ref` there (with the clone token, if
   any, as described under "Private repositories"), deletes the payload, and records its log and
   exit code for `main`.
3. A `template`-delivered `run.sh` at `${NOMAD_TASK_DIR}/run.sh` is what the `main` task execs:
   - (build/agent) replays the source task's log and exits with its code if it failed,
   - expands `env_json` into `export`s (`jq`; keys that aren't shell variable names are skipped),
   - exports the job's named secrets, which came in the payload (see "The dispatch payload"),
   - (build/agent) `cd`s into the checkout,
   - runs `script.sh` under `run_with_timeout $T` (see "Portable timeout" below), where
     `T="${timeout_seconds:-3600}"`,
   - exits with `script.sh`'s exit code, which becomes the Nomad task's (and therefore the
     allocation's, and therefore `Job.ExitCode`'s) exit status.
4. On the `macos` pool only, a root `cleanup` poststop task runs once `main` has ended (see the
   next section). It always exits 0; the job's exit code is still `main`'s.

### Jobs sharing a macOS VM

**Legacy only.** Current Linux and macOS job VMs both have one slot and are deleted after
each attempt. They are never shared between jobs.

A shared macOS pool has no containers: every job of every kind (shell included) runs as a plain
process of the one unprivileged user `_grovejob`, never root, in a VM that is reused until its
TTL and that can run several jobs at once. The templates do this about it:

- **Each job has its own home.** The root task that runs before `main` (`source` for a build or
  an agent, `prepare` for a shell job) creates `${NOMAD_ALLOC_DIR}/data/grove/home` (it refuses,
  failing the job, if that allocation's state directory already exists), hands it to `_grovejob`
  with mode 0700, and `run.sh` exports it as `HOME`, failing if it is missing, a symlink or not
  the job user's. Nothing uses the account's own home (`/private/var/grove-job`) any more, so a
  `~/.gitconfig`, `~/.npmrc`, shell profile or PATH shim written by one job is not there for the
  next. `TMPDIR` is the task's own Nomad temp directory, as before. A toolchain job's
  `CARGO_HOME` (`$HOME/.cargo-grove`) is now per job too, so crates are downloaded again by each
  job rather than shared.
- **Leftover processes are killed.** Nomad kills the `main` task's own process group; a process
  that left the group (a daemon, `nohup … &` under `setsid`) used to survive in the VM, as the
  same user the next job runs as, where it could read that job's files and its processes'
  environment (named secrets, credential placeholders). Now:
  - `cleanup` kills every `_grovejob` process that still carries this allocation's
    `NOMAD_ALLOC_ID` in its environment, which every process the job started inherited. This
    works while other jobs are running, but a process that cleared or changed its environment is
    not found this way.
  - The root tasks keep a record of the jobs running in the VM (`/private/var/run/grove-jobs`,
    root's alone, one file per allocation holding the time after which the job cannot still be
    running: its timeout plus a margin). Whenever **no other job is running in the VM**, at the
    start of a job (`source`/`prepare`) and at its end (`cleanup`), every process of `_grovejob`
    is killed (`pkill -KILL -U _grovejob`). So a job that starts on an idle VM starts with no
    process of an earlier job alive, whatever that process did to hide.
  - `cleanup` then deletes the job's home, as the job user.

**What this does not give you.** Jobs that run *at the same time* in one macOS VM are not
isolated from each other: they are the same user, so one can read and write the other's
checkout, home and temp files, signal its processes and read their environment, and nothing in
these templates can prevent that. A process that hid from the first kill also survives for as
long as the VM never goes idle (some other job always overlapping), and can read the jobs that
run meanwhile. The record is kept by the jobs' own root tasks, so if `cleanup` does not run for
an allocation (the VM's Nomad client died), its record holds the sweep off until its time is
up. The rest of a finished job's allocation directory (its checkout) stays readable by later
jobs until Nomad garbage-collects it. If jobs that don't trust each other must not share a
machine, give the pool one job per VM (`jobCPU`/`jobMemory` sized so only one fits), use a
sealed pool (`network: isolated`: a sealed macOS VM runs one job and is deleted), or use a Linux
pool, where every job is its own container.

None of this has been exercised on a real macOS VM yet: the scripts are tested against
stand-ins for `ps`, `pgrep`, `pkill` and `sudo` (`nomad/jobs/macjobs_test.go`). In particular,
`ps -E` showing root another user's environment and Nomad running the poststop task after a
cancelled job are assumed, not verified. When upgrading with jobs still running on a shared
macOS pool, drain them first: a job dispatched from the older templates has no record, so the
first new job's sweep would kill its processes.

### Sealed pools: the job runs from the control plane

Every production job runs through `nomad/jobs/sandbox.nomad.hcl`, under the distinct
`grove-sealed-v1-<kind>-<pool>` ID, for a pool with `network: isolated`.
Its VMs run no Nomad client (they can't reach home), so the allocation is a single raw_exec task
`main` on the control plane's own Nomad client (constraint `${meta.grove_sandbox_host} = "true"`),
running `grove sandbox run` (`internal/sandbox`). The meta and payload contract above is
unchanged; what differs is where each step happens:

- the payload (with any clone token) is read and deleted by `grove sandbox run`, which fetches the
  repository on the control plane using canonical GitHub URLs, a validated public address pinned
  for the connection and no redirects. `--no-checkout` keeps repository working-tree files from
  being written there; the token is excluded from the bundle sent to the guest;
- that `.git`, `script.sh`, an `env.sh` built from non-secret `env_json`
  (minus `GH_TOKEN`/`GIT_TOKEN`) and a
  `run.sh` wrapper are copied into a fresh container (`docker create --init --network none
  --pull never`, the preloaded pool runner image, `--cpus`/`--memory` from the pool's job sizing) in one of the pool's sealed VMs, through
  Orchard exec; the container checks out `ref` in `/workspace` (exit 1 if it can't), then runs
  `script.sh` there under `timeout $T`;
- its stdout and stderr stream into the task's own (`docker logs --follow --timestamps`, resumed
  without repeats if the stream drops), so `GET /jobs/{id}/logs` reads the same;
- the task exits with the container's exit code; 124 on a timeout; 125 when the VM stopped
  answering for a minute, which `internal/dispatch` reports as `lost` for a sealed pool (a script's
  own 125 is reported as 1);
- (build) `./artifacts/**` are copied out by the control plane and stored under
  `<artifact_prefix>/` in its artifact store, a directory on its own disk (`artifacts.dir` in
  `config.yaml`, default `~/.local/state/grove/artifacts`; files 0600, written by atomic rename).
  Only regular files are taken, at paths that stay inside `artifacts/`; at most 2 GiB per job.

Both Linux and macOS VMs have exactly one slot and are deleted after the attempt, including
failure and cancellation. A VM marked as previously used is discarded instead of reused.

A sealed **macOS** pool (`--os darwin`) has no container runtime, so the same steps run as plain
processes, through `sudo` over the same Orchard exec:

- the bundle is unpacked, as the job user `_grovejob`, into a fresh run directory
  `/private/var/grove-job/runs/<alloc>` (mode 0700): `workspace/` (the `.git`; `run.sh` checks out
  `ref` there), `grove/` (`run.sh`, `script.sh`, `env.sh`) and `tmp/` (the job's `TMPDIR`);
- a detached root launcher starts `run.sh` as `_grovejob` in its own process group, with an
  empty environment plus `HOME`, `USER`, `LOGNAME`, `TMPDIR`, the image's `PATH` and the caller's
  `env.sh`; the job's stdout, stderr and exit code go to a root-only directory
  `/private/var/grove-sandbox/<alloc>` that the job can't write;
- logs are followed with `tail -c +<offset> -f`, resumed at the exact byte if the stream drops;
- the job's timeout is kept by `run.sh` itself, on macOS and Linux alike (no `timeout(1)`: macOS
  has none, and uutils' — Ubuntu 26.04's default — exits 124 or dies leaving the job running when
  it is TERMed): the script runs in its own process group, which gets TERM at the limit and KILL
  10 seconds later, and the job reports 124. `grove sandbox run` keeps a backstop timer too: past
  the timeout (plus a minute) it sends TERM to the job's process group, then KILL to it and to every
  process of the job user. A cancel TERMs the job once and reports the job's own exit status, as
  `docker stop` would;
- `./artifacts` is read back as a tar, as the job user;
- the job's CPU/memory sizing and runner image don't apply: the job has the whole VM. Once it's
  over, grove deletes the run directory and then the VM itself, which the fleet reconciler
  recreates from the image, so no job ever runs in a VM another job has used.

Exit codes are the same as on a Linux sealed pool (124, 125 → lost, a script's own 125 → 1).

### When a sealed pool's VM dies: reruns, quarantine, sick machines

Jobs waiting for a VM slot of a pool start in the order they were submitted. Each waiting
`grove sandbox run` holds a ticket in `<state>/grove/sandbox-queue/<pool>/`, and a job takes a
free slot only when fewer jobs are waiting ahead of it than there are free slots.

When a job's VM stops answering, `grove sandbox run` reruns the job in another VM, on another Mac
when the pool has one. A job runs at most 3 times. Only a lost VM starts a rerun: a script that
fails, times out or is canceled is never rerun. `JobRequest.retryLost` decides; when it isn't set,
build and shell jobs are rerun and agent jobs are not, since an agent may already have pushed or
posted something.

A job lost on 2 different Macs, after its script started, is a poison pill: it most likely takes
the machines down itself. grove stops running it, and it ends `failed` with `quarantined: true`
and a `failureReason` that names the Macs. A VM lost before the job's script started says nothing
about the job, so it doesn't count.

The driver writes each job's runs to `<state>/grove/attempts/<job id>.json` on the control
plane. The job itself never runs there. `grove serve` folds the record into `Job.attempts` and
`Job.placement`, then deletes it once the job has ended. `grove serve` also watches the attempts
of the last hour:

- a VM that lost 2 different jobs, with none finishing in it in between, is deleted, and the
  fleet reconciler rebuilds it;
- a Mac whose VMs lost 3 different jobs, in at least 2 of its VMs and with none finishing in
  between, has its scheduling paused, so no new job goes to it until an operator runs `grove
  worker resume`.

Quarantined jobs are left out of both counts, and so are `evicted` attempts: when a Mac is snoozed
with `grove worker snooze --now`, the driver stops the job in that Mac's VM and reruns it in
another machine's, recording the first attempt as `evicted`. It is not a loss, so it never counts
toward quarantine, the 3 runs or the health rules above.

A job that cannot start because of a snooze is queued, not failed. Its `pendingReason` says so
and `queuedUntil` is when the snoozed worker is due back. The queue belongs to the pool: any other
matching worker takes the job as soon as it is free, and the 30 minute pending timeout counts
from `queuedUntil`. A shared-pool job moved off a snoozed worker by `--now` lists the moves in
`evictions` (`worker`, `at`, `reason`).

### When a shared pool's VM or Mac goes away: reruns and poison pills

**Legacy record handling.** Shared submissions are disabled in production. On a strict server,
a lost shared job and its replacement are stopped rather than allowed to run another attempt.

Macs come and go: a laptop sleeps, a Mac reboots or is unplugged, a worker leaves the fleet. A
shared pool's job on such a Mac is rerun on the pool's other VMs by the same rules as a sealed
pool's (`internal/dispatch/reschedule.go`):

- Nomad marks the job's allocation `unknown` once the VM stops answering. The job page keeps
  showing it `running`: the VM may just be on a slow network. After a minute without contact grove
  calls it lost, records the attempt (`attempts[]`, with its `alloc`, `vm`, `worker` and whether
  the script had started) and dispatches the job again. Any worker of the pool may take it; the
  rerun carries nothing about the lost one. The old Nomad job is purged, so if the Mac comes back
  its copy is stopped there.
- A job runs at most 3 times. Only a lost VM starts a rerun, and `retryLost` decides as above:
  agent jobs end `lost`.
- A job lost after its script started on 2 different Macs is quarantined: it ends `failed` with
  `quarantined: true`, and is not run again.
- A resubmitted poison pill doesn't get to take down two more Macs: a job with the same kind,
  pool, repo, ref and script as one quarantined in the last 24 hours is quarantined the first time
  it is lost after its script started. A different script, or a day later, starts afresh.
- Whenever grove ends such a job, it stops its Nomad job first, so nothing of it runs later behind
  grove's back.

Nomad itself never reruns a lost allocation: it does by default, even with `reschedule
{ attempts = 0 }` (checked on Nomad 2.0.7), so the job templates set `disconnect { replace =
false, lost_after = "24h" }`. A shared pool's losses also feed the health rules above, with one
difference: a shared VM that lost 2 different jobs is rebuilt, but a Mac is never paused for a
shared pool's losses, because a Mac leaving loses every job on it at once and is welcome back.

Where a pool runs follows from the fleet itself: every Mac that is up and can get the pool's image,
learned as Macs come and go, with no Mac named in fleet.yaml (docs/OPERATIONS.md "Where pools run:
every Mac that is up and can get the image").

### Artifact retention

Artifacts are kept briefly, so the artifact store never grows without bound: `grove serve` deletes a
job's `<artifact_prefix>/` **15 minutes** after the job succeeded and **1 hour** after any other end
(failed, canceled, lost), counting from the later of the job's finish and its last upload. Files
under `jobs/` that belong to no job grove knows about expire 1 hour after their last write. Once
deleted, the job's `artifacts` list is empty and `artifactsExpiredAt` says when. Both durations
are set in `config.yaml`:

```yaml
artifacts:
  dir: /home/you/.local/state/grove/artifacts   # where the store lives (set by grove install)
  retention:
    success: 15m
    failure: 1h
```

Older `config.yaml` files may still carry `endpoint`, `bucket`, `accessKey` and `secretKey` from
when artifacts lived in MinIO; they still load, are ignored (`grove serve` logs a warning), and
re-running `grove install --role control-plane` removes them.

The sweep runs with the job reconciler (every 30 seconds), so a deletion can land up to that much
after its deadline. Download what you need to keep.

### Portable timeout: macOS raw_exec hosts have no GNU `timeout(1)`

GNU coreutils' `timeout(1)` does not exist on stock macOS (no coreutils installed by default), but
every `run.sh` used to `exec timeout $T bash -eo pipefail script.sh` unconditionally. On a `macos`
pool node (`raw_exec` driver, native process, no container) that failed every dispatch with exit
127 (`…/run.sh: line N: exec: timeout: not found`) before ever running the caller's script.

Each `run.sh` now defines a `run_with_timeout` shell function instead of calling `timeout`
directly:

- If `command -v timeout` finds a real `timeout` binary (true inside the `docker`-driver `linux`
  pool's `grove-runner` image, which is Linux-based and carries GNU coreutils), it's used
  directly — same behavior as before.
- Otherwise (macOS raw_exec, bash 3.2 at `/bin/bash`), the command runs in the background (under
  `set -m` so it lands in its own process group — see below) under a watchdog subshell that sleeps
  `$T`, sends `kill -TERM "-$pid"`, then polls (`ps -o stat=`, once a second, up to 10s) until the
  target is gone or a zombie before sending `kill -KILL "-$pid"` as a fallback. A marker file
  records whether the watchdog actually fired, so `run_with_timeout` can `return 124` exactly when
  it did — preserving the same contract `internal/dispatch` already relies on (124 ->
  `Job.TimedOut`) regardless of which path ran.
- The grace-period loop polls with `ps` instead of a blind `sleep 10` for a second, load-bearing
  reason beyond responsiveness: on macOS's bash 3.2, sending `kill -TERM` from this watchdog
  subshell straight into a `sleep 10` (no intervening forked process) could leave the main flow's
  `wait "$pid"` below stuck indefinitely — the target process died right away, but run.sh's own
  blocking `wait` for it never woke up, an apparent SIGCHLD-notification race specific to old
  bash's job-control implementation without a controlling terminal (as is the case for both a
  Nomad raw_exec task and this fix's own test, which runs run.sh via Go's `os/exec` — no tty).
  Forking `ps` here — a real, unrelated child process, not merely another builtin — reliably
  un-sticks it: repeated empirical testing (`nomad/jobs/nomadjobs_test.go`'s
  `TestRunSHPortableTimeout` "times out and exits 124" case, which took the full 30s instead of
  ~1s without this) never reproduced the hang once a real `ps` fork was in the path between the
  `kill -TERM` and the eventual `wait`. If this ever needs revisiting, the reproduction is: drop
  the `ps` poll for a blind `sleep 10; kill -KILL ...` and rerun that test.
- The kill targets the negative pid (`-$pid`, the process **group**), not the pid itself. `"$@"`
  is `bash -eo pipefail script.sh`, and the dispatched `script.sh` typically ends in its own
  foreground command (e.g. a `sleep`, a long-running build step); signaling only the immediate
  `bash -eo pipefail` wrapper kills that wrapper but leaves any such grandchild orphaned and
  running for its full, unbounded duration — a real bug caught by this fix's own test
  (`TestRunSHPortableTimeout`'s "times out and exits 124" case took the full 30s instead of ~1s
  before `set -m` + `-$pid` was added). `set -m` (enabling job control) is what makes `&` place
  `"$@"` in a new process group in the first place — off by default in a non-interactive script,
  so it's toggled on immediately before backgrounding and back off immediately after.
- Either path installs a `trap ... TERM INT` that forwards a signal Nomad sends the task (e.g. on
  `kill_timeout` during a cancel) to the child process, since the fallback path no longer `exec`s
  into `timeout` and therefore keeps `run.sh`'s own bash process as the one Nomad signals.
- `build.nomad.hcl`'s `run.sh` (which captures `code=$?` under `set +e` and exits with it, rather
  than `exec`ing into the last command) calls `run_with_timeout` the same
  way; `shell.nomad.hcl`/`agent.nomad.hcl` call it followed by an explicit `exit $?`, since neither
  had anything left to do after the script previously.

See `nomad/jobs/nomadjobs_test.go`'s `TestRunSHPortableTimeout` for the regression test — it
extracts the real, HCL-unescaped `run.sh` body via `jobspec2` and runs it directly with
`/bin/bash`, so it exercises whichever of the two `run_with_timeout` paths matches the machine
running `go test` (the fast path if that machine happens to have `timeout` on `PATH`, the fallback
otherwise).
4. `internal/dispatch` polls (or streams via `Logs`) the allocation the same way regardless of
   pool — the pool-specific driver difference (`raw_exec` on macOS, `docker` on linux) is fully
   contained inside the job template and invisible to callers.

## Job environments

**Legacy capability reference.** Current offline submissions reject `JobRequest.environment`,
including custom images and native toolchain requests. Bake the required runtime into the
VM image. The validators and tests below are retained for older records and templates.

A `build` job can name the image its script runs in, so a project brings its own toolchain
instead of the pool's `grove-runner`:

```json
{"kind": "build", "pool": "linux", "repo": "https://github.com/acme/app", "script": "make test",
 "environment": {"image": "ghcr.io/acme/builder@sha256:<64 hex>"}}
```

The caller only *requests* an image; the control plane decides. `Submit` returns 400 unless all of
these hold:

- The reference is `<registry>/<repository>@sha256:<64 lowercase hex>`: an explicit registry host
  (`ghcr.io/…`, `host:5000/…`, `localhost/…`), a lowercase OCI path, a digest, at most 512 bytes. A
  tag can be repointed after review; a digest cannot.
- **A tag is accepted, but the control plane pins it.** `ghcr.io/acme/builder:v1` is accepted when
  the pool allows `ghcr.io/acme/builder` (see below) and the control plane can resolve the tag: at
  submit it asks the registry for the tag's digest (an OCI distribution `HEAD
  /v2/<repo>/manifests/<tag>`, authenticated with the credential armed by `grove registry pull
  enable` when that covers the repository, anonymous otherwise) and runs the job as
  `ghcr.io/acme/builder@sha256:…`. The job record, dispatch meta (`task_image`) and the Nomad job all
  carry only that digest, so a tag moved after submit changes nothing for this job, and a retry
  runs the same bytes. If the registry can't be reached, refuses the credential or has no such
  tag, `Submit` returns 400 naming the image; it never falls back to the tag. A reference with no
  tag at all (`ghcr.io/acme/builder`) is refused too. A macOS toolchain job ignores `image`, so it
  is not resolved.
- The job's pool lists the repository in fleet.yaml `environments.allow`:

  ```yaml
  pools:
    - name: linux
      environments:
        allow:
          - ghcr.io/acme/            # a prefix: ends in "/", each path below it
          - registry.example.com/team/builder   # an exact repository
  ```

  Entries need an explicit registry host and no tag or digest; a prefix matches at the `/`
  (`ghcr.io/acme/` does not allow `ghcr.io/acme-evil/x`). A pool with no `environments` block
  accepts none, and `grove serve` refuses the block on the `macos` pool and on sealed pools.
- The kind is `build` (agent and shell jobs have no `environment` yet) and the pool is a shared
  Linux pool.

**Image contract.** The image needs `/bin/bash`, coreutils and `jq` (`run.sh` checks for `jq` first
and fails with a clear message). It does not need `git`: cloning is a separate step. grove runs
it with `entrypoint = ["/bin/bash"]` (the image's own ENTRYPOINT never runs), as `root` in the
container whatever its `USER` says, with a 15-minute `image_pull_timeout`; Nomad's image GC removes
a pulled image a day after its last use (`images/linux-worker/files/client.hcl`).

**How it is delivered.** build.nomad.hcl's `main` task has `image = "${NOMAD_META_task_image}"`.
(Nomad does interpolate `NOMAD_META_*` in the docker `image` field; [hashicorp/nomad#6247], once
cited here as open, is closed. `TestTaskImageInterpolationRealNomad` proves it against a real
agent.) grove sets meta `task_image` on **every** build dispatch: the validated environment image,
else the pool's `runnerImage`. With it missing the task fails to start, never runs a guessed image.
A caller's `Meta["image"]` is no longer forwarded anywhere; it only round-trips in
`grove_meta_json`. A redispatch (eviction, fallback) carries the meta unchanged; one for a build
older than `task_image` gets its pool's runner image, and an environment job missing it fails.

**Security.** The `source` prestart task, which holds the private-repo clone token, always runs in
the pool's trusted `runnerImage`, never in the environment image; the environment image runs only
the caller's script, which never sees that token (see "Private repositories"). The allowlist is
the trust decision: an allowed repository is code the operator vouches for, pinned to a digest so
the vouching can't be changed under them. Jobs still get no docker socket (`allowDockerSocket` is
refused), so an environment image gains nothing over the runner image except its contents.

The feature is advertised as `features: ["environment", "toolchain"]` in `/healthz`, so a client
can tell a server that would silently ignore a field from one that enforces it.

### Native toolchain on macOS

macOS has no containers, so an image can't be the environment there. An `environment` can instead
carry a `toolchain`: exact versions of native tools, installed on the macOS worker by a dedicated
user and cached by the hash of the spec.

```json
{"kind": "build", "pool": "linux", "repo": "https://github.com/acme/app", "script": "cargo test",
 "environment": {"image": "ghcr.io/acme/builder@sha256:<64 hex>",
   "toolchain": {"rust": {"version": "1.99.1", "components": ["clippy", "rustfmt"]},
                 "node": {"version": "22.11.0"}, "python": {"version": "3.12.7"}}}}
```

`Submit` returns 400 unless the toolchain passes these checks:

- The tools are a fixed set: `rust`, `node`, `python`. At least one; any other key is refused.
- Versions are exact: rust `1.x.y`, node `x.y.z`, python `3.x.y`. `"22"`, `"latest"`, `"nightly"`,
  ranges and prefixes like `v22.11.0` are refused, so the same spec always installs the same bytes.
- rust `components` are a subset of `clippy`, `rustfmt`, `rust-src`, `llvm-tools`.
- The canonical encoding (below) is at most 1 KiB.

grove does not forward the caller's JSON. It re-marshals the validated spec (keys sorted, components
sorted and unique, no whitespace) and sets meta `toolchain_json` to that, and `toolchain_hash` to the
hex sha256 of `"grove-toolchain/1\n"` followed by it. `Submit` is the only place either is set; a
caller's `Meta` never reaches them. A redispatch carries both unchanged and refuses to send a
toolchain job that lost them.

Where such a job can run:

- **A Linux pool:** as above, with the image required and validated (the image is what runs there).
  It never moves to macOS (see "A job runs on its pool's OS, or not at all"): submit it to the
  macOS pool to run it there natively.
- **A macOS pool, submitted directly:** only a shared macOS pool with `toolchains: {enabled: true}`
  in fleet.yaml, and only an environment with a toolchain. `image` is optional and ignored; the
  job's `task_image` is the pool's runner image. `fleet.Load` accepts `toolchains` only on the
  shared `macos` pool, never on a Linux or sealed pool, and still refuses `environments` there.

On the worker the installer runs as `_grovetool` from root-owned code and writes the cache; the job
runs as `_grovejob`, which can read the cache but not write it (spec S22).

[hashicorp/nomad#6247]: https://github.com/hashicorp/nomad/issues/6247

## HCL escaping in `run.sh`

Each `nomad/jobs/*.nomad.hcl` template embeds its `run.sh` as a `template { data = <<-EOF ... EOF }`
heredoc. Nomad parses the **entire** job file — including that heredoc — as HCL2, and HCL2 treats
any `${...}` anywhere in a string (heredocs included) as *its own* template interpolation, not as
bash. `run.sh` is bash, and bash's default-value syntax (`${VAR:-default}`) is not valid HCL
expression syntax, so an unescaped bash expansion like `${NOMAD_META_timeout_seconds:-3600}` fails
Nomad's parser with an error like `Invalid character` / `Template interpolation doesn't expect a
colon at this location`. This is a real bug that broke every `grove serve` startup (`EnsureJobs`
failed to register all three job kinds) before it was fixed here.

**Rule for editing `run.sh` inside any of these templates:**

- **Plain env var read, no default** (`${FOO}`) — drop the braces and write bash's bare form,
  `$FOO`, instead (valid whenever `$FOO` isn't immediately followed by another identifier
  character). HCL only treats `${` specially, so a brace-less `$FOO` passes through untouched and
  bash still expands it normally at runtime, since Nomad exports `NOMAD_TASK_DIR`,
  `NOMAD_META_<key>`, `NOMAD_ALLOC_ID`, etc. as real environment variables in the task's process.
- **Needs bash syntax that requires braces** (`${VAR:-default}`, `${VAR:+alt}`, nested defaults,
  etc.) — keep the braces but escape the leading `$` by doubling it: `$${VAR:-default}`. Nomad's
  HCL2 template parser turns a literal `$${` into a literal single `$` in the rendered output,
  which is exactly the bash syntax you want; a stray `%{` (Nomad's *directive* syntax, used for
  `for`/`if` inside templates) would need the same doubling (`%%{`) if it ever shows up in bash
  content, though none of these templates currently need it.
- **Genuine Nomad-side interpolation** — `${meta.pool}` in a `constraint` block, `${NOMAD_TASK_DIR}`
  in `config.args` (outside any heredoc) — stays exactly as `${...}`, unescaped. These are resolved
  by Nomad itself, not by bash, and are unaffected by this bug (they're not inside the `run.sh`
  heredoc).

When in doubt, prefer the plain-`$NAME` form — it sidesteps the escaping question entirely and is
what most of `run.sh` uses today.

## Testing the contract

```console
$ go test ./nomad/...                    # renders every (kind × pool) job,
                                          # asserts its shape, and parses it with Nomad's own
                                          # jobspec2 library (github.com/hashicorp/nomad/jobspec2)
                                          # offline — the same regression check that would have
                                          # caught the HCL-escaping bug above without needing a
                                          # live Nomad cluster.

# against a real cluster: nomad/jobs/*.nomad.hcl is a Go text/template (see the {{.Kind}}/{{.Pool}}
# placeholders), not valid HCL on its own — render it first (e.g. via the `render` helper used in
# nomadjobs_test.go, or by having grove's own EnsureJobs write it out), then:
$ nomad job validate /tmp/rendered-build-macos.hcl
$ echo 'echo hello from grove' > /tmp/script.sh
$ nomad job dispatch -meta requester=cli -payload /tmp/script.sh grove-shell-linux
$ nomad job dispatch -meta requester=cli -meta repo=https://github.com/gm2211/grove -meta ref=main \
    -payload build-script.sh grove-build-linux
```

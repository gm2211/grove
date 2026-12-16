# grove — the orchestrator contract

This is the contract an external agent orchestrator's `grove` executor (a job-executor backend
that hands work to grove) uses to drive grove: which endpoints it calls and why, how a work unit
maps onto a `JobRequest`, how grove's `Job.status` maps back onto a typical orchestrator status
vocabulary, the idempotency-key convention that makes orchestrator retries safe, and how to
wait for status-only completion. Read this if you're implementing or debugging a `grove`
executor. For the underlying job-template/dispatch mechanics (how `kind`+`pool` map onto Nomad
jobs, what runs inside the allocation), see `docs/JOBS.md` — this doc only covers the
orchestrator-facing surface.

## Endpoints the executor calls

Full endpoint list and response shapes: ARCHITECTURE.md → "grove HTTP API (v1)". From the
orchestrator's side, a `grove` executor only ever touches three of them:

| Executor action | Endpoint |
|---|---|
| Submit a work unit | `POST /jobs` |
| Poll status until terminal | `GET /jobs/{id}` |
| Cancel a running work unit | `DELETE /jobs/{id}` (or `POST /jobs/{id}/cancel` — same operation) |

`GET /fleet`, `/vms/{name}/recycle`, `/workers/{name}/pause`/`resume` and `GET /healthz` are
operator/UI surface, not part of the orchestrator contract — the executor never calls them.

## Work unit → JobRequest

| Orchestrator work-unit field | grove JobRequest field | Notes |
|---|---|---|
| `kind: repo-verify \| repo-lint \| repo-deploy` | `kind: "build"` | deploy is a build with a deploy script — no separate grove kind |
| `kind: agent-session` | `kind: "agent"` | |
| `source.remoteUrl` | `repo` | |
| `source.commit` | `ref` | |
| `script.command` + `script.args` | `script` | shell-quoted and joined into one string (grove's `script` is a single bash command run via `bash -eo pipefail`) |
| `secretRefs` | — | Named secrets are refused for current offline jobs. |
| (nothing — a property of the control plane, not the work unit) | — | cloning a PRIVATE `repo` needs an operator to have armed a credential on the control plane (`grove github enable`); an orchestrator never sends one. See [docs/JOBS.md](JOBS.md#private-repositories) |
| `constraints` | `pool` | the executor picks the first matching pool label — grove itself doesn't interpret orchestrator-side constraints |
| `taskId` + `runId` | `idempotencyKey` | convention: `<orchestrator>:<taskId>:<runId>` — see below |
| request correlation fields (issue id, repo, task id) | `meta` | request metadata only; runtime `Job.meta` is withheld. Keep the orchestrator's correlation mapping locally |
| the work unit's own deadline/timeout, if any | `timeout` | **send a duration string** ("30m", "2h", "90s") — a JSON number is also accepted but means SECONDS, never nanoseconds/milliseconds; omit entirely for no timeout. Sending anything that looks like a millisecond count as a bare number (e.g. `120000` meaning 2 minutes) is the one mistake this field cannot detect for you: `120000` is parsed as 120000 *seconds* (~33h), not 2 minutes — always prefer the string form. Sub-second timeouts (`0 < timeout < 1s`) are rejected with 400. |

Example submitted `JobRequest` for a `repo-verify` work unit:

```json
{
  "kind": "build",
  "pool": "linux",
  "repo": "https://github.com/gm2211/grove",
  "ref": "a1b2c3d",
  "script": "make verify",
  "timeout": "30m",
  "idempotencyKey": "orch:task-1234:run-2",
  "meta": {
    "taskId": "task-1234",
    "issueId": "bd-9981",
    "repo": "gm2211/grove"
  },
  "requester": "orchestrator"
}
```

`POST /jobs` returns `{"id": "<job id>"}` — `201 Created` when a new job was dispatched, `200 OK`
when `idempotencyKey` matched an existing job (nothing was re-dispatched).

## Status mapping

| grove `Job.status` | Typical orchestrator status |
|---|---|
| `pending` | `pending`. A pending job, optionally with `queuedUntil`, is waiting (for a free worker, or for a snoozed one), not failing; keep waiting, do not resubmit. `evictions` lists times it was moved off a snoozed worker |
| `running` | `running` |
| `success` | `succeeded` |
| `failed` | `failed` |
| `canceled` | `cancelled` |
| `lost` | `lost` |

`lost` deliberately does **not** collapse into `failed`: it means the allocation itself
disappeared (a node died, a driver/setup error, Nomad lost track of it) rather than the script
running and exiting non-zero. Use the typed status and `quarantined` flag to decide retry policy; free-form `failureReason`
and `pendingReason` are withheld. Related `Job` fields useful to the executor:

- `timedOut` — the script hit its own `timeout` wrapper inside the allocation (run.sh, not an
  orchestrator-side timeout); a `timedOut: true` job is `status: "failed"`, not `lost`.
- `placement` — `{allocId, nodeId, vmId, workerId}`, which alloc/node/VM/worker the job ran on.
  Not needed to interpret status, but useful for debugging a flaky worker (correlate several
  `lost` jobs by `workerId`).
- `quarantined` — on a sealed pool, grove already reruns a job whose VM died, up to 3 runs in all,
  on another machine where it can. A job lost on 2 different machines is stopped instead and ends
  `status: "failed"` with `quarantined: true`: it most likely takes the machines down itself, so
  treat it as a failure, not as transient, and don't resubmit it unchanged. A sealed pool's job
  that still ends `lost` has already used its reruns (or asked for none, see `retryLost`).
- `attempts` — on a sealed pool, one entry per run: `{vm, worker, startedAt, finishedAt, outcome,
  exitCode}`, with `outcome` one of `running`, `exited`, `lost`, `setup`, `canceled`.

## Idempotency key convention

Use `<orchestrator>:<taskId>:<runId>` as `JobRequest.idempotencyKey` for every submit. An
orchestrator's own retry logic may re-submit a work unit after a network blip without knowing
whether the first `POST /jobs` actually landed on the server. Submitting the same key again
doesn't dispatch a second Nomad job — grove returns the already-dispatched `Job` (`200 OK`
instead of `201 Created`), so a retried submit is safe by construction; the executor never needs
its own dedupe table.

## Status-only completion

Poll `GET /jobs/{id}` until status is `success`, `failed`, `canceled` or `lost`. A job may remain
`pending` while it waits for capacity; do not resubmit merely because it has not started. On a
network failure, retry the status request. For uncertain submissions, reuse the idempotency key.

All job logs and artifacts are disabled, including historical output. The log and artifact HTTP
routes return 403; follow flags, offsets and content negotiation cannot enable them. Do not open
log streams, retry their refusal, or expect `Job.artifacts` URLs. Status responses also withhold
runtime metadata and free-form diagnostics. Operators have no output override.

`grove dispatch --follow` provides the same status-only wait from the CLI and returns the job's
exit code. MCP's `grove_run` waits by polling status and returns no log tail; there is no logs tool.

## CLI walkthrough

These commands use the configured device credential without placing it in command arguments:

```bash
grove dispatch --pool linux --kind build --repo https://github.com/you/app --ref main --follow -- 'make test'
grove jobs get <id>
grove jobs cancel <id>
```

The script and its dependencies must work offline. No stdout, stderr, report file or other
artifact is returned. Historical artifact files remain inaccessible through Grove and expire
under the existing retention policy; changing retention cannot enable downloads.

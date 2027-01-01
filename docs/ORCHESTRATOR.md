# grove — the orchestrator contract

This is the contract an external agent orchestrator's `grove` executor (a job-executor backend
that hands work to grove) uses to drive grove: which endpoints it calls and why, how a work unit
maps onto a `JobRequest`, how grove's `Job.status` maps back onto a typical orchestrator status
vocabulary, the idempotency-key convention that makes orchestrator retries safe, and how to
resume a dropped NDJSON log stream. Read this if you're implementing or debugging a `grove`
executor. For the underlying job-template/dispatch mechanics (how `kind`+`pool` map onto Nomad
jobs, what runs inside the allocation), see `docs/JOBS.md` — this doc only covers the
orchestrator-facing surface.

## Endpoints the executor calls

Full endpoint list and response shapes: ARCHITECTURE.md → "grove HTTP API (v1)". From the
orchestrator's side, a `grove` executor only ever touches five of them:

| Executor action | Endpoint |
|---|---|
| Submit a work unit | `POST /jobs` |
| Poll status (no active log stream, or after a disconnect) | `GET /jobs/{id}` |
| Stream / resume logs | `GET /jobs/{id}/logs?follow=1&sinceOffset=N` (NDJSON) |
| Fetch a completed build's output | `GET /jobs/{id}/artifacts/{path}` (URL comes from `Job.artifacts[]`, not constructed by the caller) |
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
| `secretRefs` | `secrets` | names only — grove resolves these server-side from its secret store into env, never sent as values |
| (nothing — a property of the control plane, not the work unit) | — | cloning a PRIVATE `repo` needs an operator to have armed a credential on the control plane (`grove github enable`); an orchestrator never sends one. See [docs/JOBS.md](JOBS.md#private-repositories) |
| `constraints` | `pool` | the executor picks the first matching pool label — grove itself doesn't interpret orchestrator-side constraints |
| `taskId` + `runId` | `idempotencyKey` | convention: `<orchestrator>:<taskId>:<runId>` — see below |
| whatever the orchestrator wants round-tripped (issue id, repo, task id) | `meta` | opaque, round-tripped verbatim onto `Job.meta` — not consumed by grove's job templates, just carried |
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
| `pending` | `pending`. A pending job with `pendingReason` and `queuedUntil` is waiting (for a free worker, or for a snoozed one), not failing; keep waiting, do not resubmit. `evictions` lists times it was moved off a snoozed worker |
| `running` | `running` |
| `success` | `succeeded` |
| `failed` | `failed` |
| `canceled` | `cancelled` |
| `lost` | `lost` |

`lost` deliberately does **not** collapse into `failed`: it means the allocation itself
disappeared (a node died, a driver/setup error, Nomad lost track of it) rather than the script
running and exiting non-zero. When `status` is `lost`, `Job.failureReason` is set specifically so
the executor can classify the work unit as transient/retryable instead of a genuine script
failure. Related `Job` fields useful to the executor:

- `timedOut` — the script hit its own `timeout` wrapper inside the allocation (run.sh, not an
  orchestrator-side timeout); a `timedOut: true` job is `status: "failed"`, not `lost`.
- `signal` — the Unix signal (by name, e.g. `"SIGTERM"`) that ended the task, when known. Set on
  a `canceled` job (grove cancels via `nomad job stop`, which signals the task) and occasionally
  on `lost`/`failed` ones.
- `placement` — `{allocId, nodeId, vmId, workerId}`, which alloc/node/VM/worker the job ran on.
  Not needed to interpret status, but useful for debugging a flaky worker (correlate several
  `lost` jobs by `workerId`).
- `quarantined` — on a sealed pool, grove already reruns a job whose VM died, up to 3 runs in all,
  on another machine where it can. A job lost on 2 different machines is stopped instead and ends
  `status: "failed"` with `quarantined: true`: it most likely takes the machines down itself, so
  treat it as a failure, not as transient, and don't resubmit it unchanged. A sealed pool's job
  that still ends `lost` has already used its reruns (or asked for none, see `retryLost`).
- `attempts` — on a sealed pool, one entry per run: `{vm, worker, startedAt, finishedAt, outcome,
  exitCode, reason}`, with `outcome` one of `running`, `exited`, `lost`, `setup`, `canceled`.

## Idempotency key convention

Use `<orchestrator>:<taskId>:<runId>` as `JobRequest.idempotencyKey` for every submit. An
orchestrator's own retry logic may re-submit a work unit after a network blip without knowing
whether the first `POST /jobs` actually landed on the server. Submitting the same key again
doesn't dispatch a second Nomad job — grove returns the already-dispatched `Job` (`200 OK`
instead of `201 Created`), so a retried submit is safe by construction; the executor never needs
its own dedupe table.

## NDJSON log resumption

`GET /jobs/{id}/logs?follow=1&sinceOffset=N` with `Accept: application/x-ndjson` streams one JSON
object per line:

```json
{"offset": 0, "streamOffset": 0, "ts": "2026-09-06T10:15:03.1Z", "stream": "stdout", "line": "cloning repo..."}
{"offset": 20, "streamOffset": 20, "ts": "2026-09-06T10:15:03.4Z", "stream": "stdout", "line": "running make verify"}
```

`offset` is a running byte counter over the *emitted* NDJSON stream itself, not any offset Nomad
tracks internally — grove replays the job's full log from Nomad's own retained start on every
request and recomputes offsets from 0 each time, only emitting (or, with `sinceOffset` set,
skipping) lines below the threshold. Practically this means: resuming after a dropped connection
is "reconnect with `sinceOffset` set to the last offset you successfully processed," not
client-side deduping of a continuous stream — the server does the skipping, the client just
remembers where it got to.

`offset` counts both streams together, in the order that one request read them. stdout and stderr
are read side by side, so the next request may order them differently, and resuming from `offset`
can then repeat stderr lines and miss stdout lines. A reader that must not lose a line uses
`streamOffset`, which counts only the line's own stream, and resumes with `sinceStdout=N` and
`sinceStderr=N`, each one past the last `streamOffset` it got from that stream.

The executor's reconnect loop, in prose:

1. Open `GET /jobs/{id}/logs?follow=1&sinceOffset=0`.
2. Read NDJSON objects one line at a time; for each, append `line` to the task's log and record
   `offset` as `lastOffset`.
3. On disconnect (network error, timeout, EOF before the job reached a terminal status): re-open
   with `sinceOffset=lastOffset+1` (or just `lastOffset` — the server's `<` comparison makes
   re-sending the last-seen offset harmless, at worst re-checking one already-processed line).
4. Stop when the connection closes cleanly *and* a `GET /jobs/{id}` poll shows a terminal status
   (`success`, `failed`, `canceled`, `lost`) — a clean close before that just means grove finished
   replaying what Nomad had buffered so far; treat it as another reconnect point, not the end.

## Artifact download

Once a `build` job reaches a terminal status, `Job.artifacts[]` is populated:

```json
{"path": "coverage.xml", "url": "/api/v1/jobs/j-8f2/artifacts/coverage.xml", "size": 4021, "contentType": "application/xml"}
```

`url` is already a full API path (`/api/v1/jobs/{id}/artifacts/{urlencoded path}`) — the executor
`GET`s it directly with the same bearer token used for everything else. grove serves the
download from the control plane's own artifact store, so the executor never needs storage
credentials or a second auth scheme.

## Curl walkthrough

```console
# submit a build job with an idempotency key
$ curl -sS -X POST https://grove.tailnet.ts.net:6120/api/v1/jobs \
    -H "Authorization: Bearer $GROVE_TOKEN" -H 'Content-Type: application/json' \
    -d '{
      "kind": "build",
      "pool": "linux",
      "repo": "https://github.com/gm2211/grove",
      "ref": "a1b2c3d",
      "script": "make verify",
      "idempotencyKey": "orch:task-1234:run-2",
      "meta": {"taskId": "task-1234", "issueId": "bd-9981"},
      "requester": "orchestrator"
    }'
# -> {"id":"j-8f2"}
```

```console
# poll status
$ curl -sS https://grove.tailnet.ts.net:6120/api/v1/jobs/j-8f2 \
    -H "Authorization: Bearer $GROVE_TOKEN"
# -> {"id":"j-8f2","status":"running",...}
```

```console
# stream logs from the start, NDJSON, following while the job runs
$ curl -sS -N "https://grove.tailnet.ts.net:6120/api/v1/jobs/j-8f2/logs?follow=1&sinceOffset=0" \
    -H "Authorization: Bearer $GROVE_TOKEN" -H 'Accept: application/x-ndjson'
```

```console
# connection dropped after offset 340 — reconnect and resume from there
$ curl -sS -N "https://grove.tailnet.ts.net:6120/api/v1/jobs/j-8f2/logs?follow=1&sinceOffset=340" \
    -H "Authorization: Bearer $GROVE_TOKEN" -H 'Accept: application/x-ndjson'
```

```console
# job finished (status: success) — download the artifact its Job.artifacts[] listed
$ curl -sS -o coverage.xml "https://grove.tailnet.ts.net:6120/api/v1/jobs/j-8f2/artifacts/coverage.xml" \
    -H "Authorization: Bearer $GROVE_TOKEN"
```

```console
# cancel a still-running job
$ curl -sS -X DELETE https://grove.tailnet.ts.net:6120/api/v1/jobs/j-8f2 \
    -H "Authorization: Bearer $GROVE_TOKEN"
# -> 204 No Content
```

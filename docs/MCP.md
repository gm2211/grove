# grove MCP server

`grove mcp` runs a [Model Context Protocol](https://modelcontextprotocol.io) server on stdio,
exposing the same fleet/job operations as the grove HTTP API (see
[ARCHITECTURE.md](../ARCHITECTURE.md) § "grove HTTP API (v1)") as MCP tools, resources and a
prompt. Point any MCP-capable client at it — Claude Code, Codex, Claude Desktop — and it can
inspect the fleet, submit jobs, and manage VMs/workers directly.

It reads `server.url` from Grove config and resolves this device's credential from macOS Keychain
(`server.tokenKeychain`). Control planes may instead use `server.token` from their owner-only
config. It opens **no network listener of its own** — it only speaks stdio to its MCP client and
HTTPS/HTTP to the configured Grove server.

## What it exposes

**Tools**

| Tool | Purpose |
|---|---|
| `grove_fleet` | Normalised fleet summary: hosts, workers online/cordoned, VMs by pool/status, nodes ready, running jobs. |
| `grove_compute` | List the fleet's GPUs (backend, model, memory, usable memory, online) and each GPU pool's load; same as `GET /compute`. Call before a GPU `grove_run`. |
| `grove_run` | Submit a job (`shell`, `build`, or `agent`) to a pool. Waits for completion by default and returns status, exit code, node and duration; pass `wait: false` to fire-and-forget (useful for long-lived `agent` sessions). `gpu`, `gpu_memory_gib`, `gpu_prefer` ask for a GPU (docs/GPU.md). |
| `grove_job_status` | Get a job's current status/exit code/node/timestamps. |
| `grove_job_cancel` | Cancel a running or pending job. |
| `grove_recycle_vm` | Drain + delete a VM by name; the fleet reconciler recreates it from its image. |
| `grove_pause_worker` | Cordon/resume scheduling on a worker Mac. |
| `grove_snooze_worker` | Snooze a worker Mac for a while (`name?`, `for?`, `until?`, `now?`); it resumes by itself. Defaults to this credential's own worker. |
| `grove_wake_worker` | End a snooze early (`name?`). Only when the owner asked: a snoozed worker is not available to jobs. |

Job output is unconditionally disabled: there is no `grove_job_logs` tool, log tail, or artifact
download. `grove_run` waits by polling job status. Job-status and recent-job resources withhold
output metadata and free-form runtime diagnostics, including from older servers and records.
There is no operator, request or environment override.

**Resources**

- `grove://fleet` — the same fleet summary as `grove_fleet`, as a JSON resource.
- `grove://jobs/recent` — the most recent 50 jobs, newest first, as JSON.

**Prompts**

- `grove_ci` — "run this repo's tests on pool X and report". Arguments: `pool` (required),
  `repo`, `ref`, `script` (all optional, default to the current repo/branch/test target).

## Register with Claude Code

```bash
claude mcp add grove -- grove mcp
```

This adds an entry to Claude Code's MCP config that runs `grove mcp` on demand; make sure
`grove` is on `PATH` for whatever shell Claude Code launches (or use an absolute path to the
binary in place of `grove` above).

## Register with Codex

Add to `~/.codex/config.toml` (or your project's `.codex/config.toml`):

```toml
[mcp_servers.grove]
command = "grove"
args = ["mcp"]
# Optional: point at a non-default config file.
# env = { GROVE_CONFIG = "/Users/you/.config/grove/config.yaml" }
```

## Register with Claude Desktop

Add to Claude Desktop's `claude_desktop_config.json` (macOS:
`~/Library/Application Support/Claude/claude_desktop_config.json`):

```json
{
  "mcpServers": {
    "grove": {
      "command": "grove",
      "args": ["mcp"]
    }
  }
}
```

Restart Claude Desktop after editing the config.

## Example tool calls

Check what's available before submitting work:

```json
{"name": "grove_fleet", "arguments": {}}
```

Run a test suite on the `linux` pool and wait for the result:

```json
{
  "name": "grove_run",
  "arguments": {
    "pool": "linux",
    "repo": "git@github.com:you/app.git",
    "ref": "main",
    "script": "make test",
    "timeout_seconds": 600
  }
}
```

Kick off a long-lived agent session without waiting, then check on it later:

```json
{"name": "grove_run", "arguments": {"pool": "macos", "kind": "agent", "script": "codex --exec 'fix the flaky test'", "wait": false}}
```

```json
{"name": "grove_job_status", "arguments": {"job_id": "<id from the previous call>"}}
```

Recycle a wedged VM:

```json
{"name": "grove_recycle_vm", "arguments": {"name": "linux-mac-1-0"}}
```

## Security

- The server never opens a listening socket; it only makes outbound HTTP calls to
  `server.url`, which should be a tailnet-only address (e.g.
  `http://grove-cp.<tailnet>.ts.net:6120`) — nothing routable from the public internet.
- `grove setup` stores a unique per-device token in macOS Keychain. Grove sends it as
  `Authorization: Bearer <token>` on each request without placing it in config, shell history, or
  process arguments. Operator can revoke one device with `grove access revoke DEVICE_ID` without
  rotating every other device.
- Enrolled device tokens can read the fleet, submit build and agent jobs, and read status for or cancel only the jobs submitted by that same device. Job env values come back as
  `[redacted]` to every caller, operator included — the keys are kept.
- Credential scopes: `read` (fleet, own jobs), `dispatch` (build + agent jobs), `dispatch:build`,
  `dispatch:agent`, `dispatch:shell` (raw `shell` jobs — never implied by `dispatch`), and
  `operator` (everything). An operator mints a non-interactive credential, e.g. for an
  orchestrator, with `grove access issue --name ci-bot --scope read --scope dispatch` (token printed
  to stdout once) — see `docs/OPERATIONS.md`.
- Raw shell jobs need the operator credential or a credential explicitly issued `dispatch:shell`.
  Named secrets are rejected until grove can resolve them. Worker pause/resume, VM recycle, join approval, and device issue/revocation
  require the control-plane operator credential.
- `grove_snooze_worker` and `grove_wake_worker` need operator scope or `worker:snooze:<worker>`.
  `grove_run` reports typed status and `queued_until` for a job queued behind a snooze;
  free-form pending reasons are withheld; `grove_fleet` counts `workers.snoozed`.
- `grove_recycle_vm` and `grove_pause_worker` require operator scope and affect real machines
  immediately.
- Every HTTP call the server makes is time-bounded; a wedged or unreachable grove server
  produces a clear tool error (e.g. "grove server unreachable at `<url>` — is `grove serve`
  running and are you on the tailnet?") rather than hanging the calling client indefinitely.

## Implementation note

The HTTP client this package uses (`internal/mcp/apiclient.go`) is a minimal, unexported
client hand-rolled directly against the "grove HTTP API (v1)" contract in ARCHITECTURE.md. A
shared `internal/apiclient` package is expected to land separately; once it does, this package
should switch over to it instead of maintaining its own client.

# nomad/jobs

Go `text/template`'d Nomad job specs for the three job kinds grove dispatches (see
`internal/dispatch`): `build.nomad.hcl`, `agent.nomad.hcl`, `shell.nomad.hcl`. They're embedded at
build time (`embed.go`, package `nomadjobs`) and rendered + registered by the grove server, once
per (kind, pool) combination present in `fleet.yaml`, as `grove-<kind>-<pool>` — e.g.
`grove-build-linux`, `grove-shell-macos`.

`probe.nomad.hcl` is not one of the three: it is the control plane's own one-line test job on one
VM's node (package `internal/nomadprobe`, spec S25), not parameterized and never dispatched.

## Rendering

Each template expects a data value with at least:

```go
type Data struct {
    Kind   string // "build" | "agent" | "shell" — must match the file being rendered
    Pool   string // "linux" | "macos" (or any future pool name)
    CPU    int    // MHz; 0 uses the template default (2000)
    Memory int    // MiB; 0 uses the template default (4096)
    RunnerImage string // validated fixed Linux outer image for this pool
    Xcode  bool   // true renders the Xcode variant of a macOS job: name suffix -xcode, constraint meta.xcode = "true"
}
```

In practice `grove serve` never renders with `CPU`/`Memory` left at 0: `internal/dispatch.EnsureJobs`
is called with a `[]PoolConfig` built from `fleet.yaml`'s `pools[].jobCPU`/`jobMemory`
(`internal/cli/serve.go`'s `poolConfigs`, via `fleet.Pool.JobCPUOrDefault()`/`JobMemoryOrDefault()`),
which defaults to 500 MHz / 1024 MiB rather than 0 — so this template's own 2000/4096 fallback only
fires for a caller that builds a bare `PoolConfig{Name: ...}` directly (some tests, or a future
caller that hasn't been taught about pool job sizing). See `docs/JOBS.md`'s "Per-job resource
sizing" for the full picture, including why a `JobRequest.Resources` hint is validated but not
actually applied per-dispatch.

```go
tmpl, _ := template.New("build.nomad.hcl").ParseFS(nomadjobs.FS, "build.nomad.hcl")
var buf bytes.Buffer
tmpl.ExecuteTemplate(&buf, "build.nomad.hcl", Data{Kind: "build", Pool: "linux"})
nomadClient.RegisterJobFile(ctx, buf.String())
```

See `nomadjobs_test.go` for a full render-and-assert example across every (kind, pool) pair.

## Sealed pools

`sandbox.nomad.hcl` replaces all three for a pool with `network: isolated` (`PoolConfig.Isolated`):
one raw_exec task on the control plane's own Nomad client that runs `grove sandbox run`, which
drives the job in one of the pool's sealed VMs from outside. It additionally takes `GroveBin` (the
absolute path of the grove binary, resolved by `EnsureJobs`), `Slots` (jobs per VM) and `OS`
(`PoolConfig.OS`: `"darwin"` for the macos pool adds `--os darwin`, which runs the job as the VM's
job user instead of in a container, one job per VM). See `docs/JOBS.md` "Sealed pools".

## The dispatch contract (fixed — shared with `internal/dispatch`)

Every rendered job:

- `type = "batch"`.
- `parameterized { payload = "required" meta_required = ["requester"] meta_optional = ["repo",
  "ref", "env_json", "timeout_seconds", "grove_meta_json", "artifact_prefix", "image",
  "task_image", "retry_lost", "toolchain_json", "toolchain_hash"] }` (`retry_lost` is read only by
  the sealed-pool template; the two `toolchain_*` keys only by the macOS `build` template, below) — a
  `JobRequest` (see `internal/dispatch/dispatch.go`) maps onto these dispatch meta keys 1:1, plus
  the request's `Script` becomes the dispatch payload (for build/agent behind a
  `grove-payload/1` header line and a clone-token line, read only by the `source` task). A job's
  named secrets (`JobRequest.Secrets`) are NOT meta: they ride in the payload too, which then is
  `grove-payload/2`, the clone-token line, one line holding base64 of a JSON object of the
  secrets, then the script, for every kind (`internal/dispatch/payload.go`; docs/JOBS.md "The
  dispatch payload"). Never add a meta key for a secret: every task sees meta.
- `constraint { attribute = "${meta.pool}" value = "<Pool>" }` so the job only ever lands on a
  node whose Nomad client meta (`client.hcl`/`grove-meta.hcl` in `images/*-worker`) says
  `pool = "<Pool>"`. Left out for a pool of GPU or cloud nodes: those set no `meta.pool`, and the
  job's `node_pool` alone holds it there.
- One task group. shell jobs have one task, `main` (plus the two macOS tasks below). build/agent jobs also have a `source`
  prestart task that alone receives the payload, clones the repo into the alloc dir with the
  clone token, deletes the payload and records its result, so the token never reaches `main`.
  It hands the job's named secrets to `main` in `${NOMAD_ALLOC_DIR}/data/grove/secrets` (0400,
  written last and only when the job will run; on macOS owned by `_grovejob`).
  On the `macos` pool `main` runs as the unprivileged `_grovejob` user for every kind, shell
  included (internal/fleet/scripts.go creates it; without `user`, raw_exec would run the script
  as the VM's Nomad client, which is root); `source` stays root.
- On the `macos` pool only, every job also has a root task on each side of `main`, because all
  jobs in a VM share the `_grovejob` user and the VM is reused: the prestart task (`source`, or
  for a shell job `prepare`, which gets no payload) makes the job's own home
  `${NOMAD_ALLOC_DIR}/data/grove/home` (0700, the job user's; `run.sh` exports it as `HOME` and
  fails without it, never the account's shared `/private/var/grove-job`), and a `cleanup`
  poststop task kills the processes the job left behind and deletes that home. Both carry the
  same `# grove:jobs` block: a root-only record of the jobs running in the VM
  (`/private/var/run/grove-jobs/<alloc id>`, under a mkdir lock) that lets them kill every
  `_grovejob` process when, and only when, no other job is running there. Jobs running at the
  same time are NOT isolated from each other. See docs/JOBS.md "Jobs sharing a macOS VM", and
  `macjobs_test.go`. `cleanup` always exits 0 and asks for the same resources as `main`
  (lifecycle tasks don't add to the group's ask). Linux renders none of this.
- `restart { attempts = 0 }` and `reschedule { attempts = 0 }` on every job — grove owns retries
  at the `JobRequest` level (a caller that wants a retry submits a new request); Nomad must not
  also retry underneath it or the two retry policies fight each other.
- The dispatched payload is written via `dispatch_payload`: `script.sh` in a shell job's `main`,
  `request` in a build/agent job's `source`.
- A `template` stanza writes an entrypoint wrapper to `local/run.sh` (`${NOMAD_TASK_DIR}/run.sh`
  at runtime). It is plain bash — no consul-template `{{ }}` directives — because Nomad already
  injects `NOMAD_META_*` and `NOMAD_TASK_DIR` as real environment variables for every task
  regardless of driver, so there's nothing left for consul-template to fill in. run.sh:
  1. Expands `NOMAD_META_env_json` (a JSON object) into `export`s via `jq`. Then exports the
     job's named secrets the same way (`jq` `@sh`): build/agent from the file `source` left, which
     it deletes before the script runs; shell from the payload's own frame, running the script
     from a copy without it. Secrets it can't read end the job with exit 1 (`secrets_test.go`).
  2. (build/agent only) replays the `source` task's clone log, exits with its code if the clone
     failed, and otherwise `cd`s into the checkout it left in the alloc dir (see docs/JOBS.md
     "Private repositories").
  3. Runs `script.sh` under `timeout ${NOMAD_META_timeout_seconds:-3600}`.
  4. Exits with `script.sh`'s exit code — the task's (and therefore the Nomad allocation's, and
     therefore the `Job.ExitCode` grove reports) exit status.
- Driver: `raw_exec` for the `macos` pool (no container runtime on macOS guests), `docker` for
  every other pool. `fleet.yaml`'s optional `pools[].runnerImage` selects that pool's fixed outer
  image; it defaults to `ghcr.io/gm2211/grove-runner` pinned by digest (`dispatch.DefaultRunnerImage`).

### Which image a build's `main` task runs

build.nomad.hcl's `main` task has `image = "${NOMAD_META_task_image}"` (Nomad interpolates
`NOMAD_META_*` in the docker `image` field; hashicorp/nomad#6247 is closed), with
`entrypoint = ["/bin/bash"]`, `user = "root"` and `image_pull_timeout = "15m"`. grove ALWAYS sets
`task_image` on a build dispatch: the job's validated, allowlisted, digest-pinned
`environment.image`, else the pool's `runnerImage`. The `source` task, which holds the clone token,
stays on `{{.RunnerImage}}`. The other kinds still run the pool's fixed `runnerImage`; they list
`task_image` in `meta_optional` for symmetry and ignore it. The legacy `image` meta is accepted
and ignored; grove no longer sets it. No job gets the VM's docker socket: it would give the job
root on the guest, past the fence that keeps jobs off home networks. See docs/JOBS.md "Job
environments".

### Native toolchains on macOS (`toolchain_json`, `toolchain_hash`)

A job's environment may carry a typed toolchain spec (`{"rust":{"version":"1.99.1","components":
["clippy","rustfmt"]},"node":{"version":"22.11.0"},"python":{"version":"3.12.3"}}`: tools rust,
node, python, exact versions, at most 1 KiB). The control plane validates it and dispatches its
canonical JSON as meta `toolchain_json` and `toolchain_hash` = hex SHA-256 of
`"grove-toolchain/1\n" + canonical JSON`. Every template lists both keys; only the macOS `build`
template acts on them (the Linux templates, and macOS `agent`, ignore them):

- **source** (root) runs, after the clone and once the clone token's file and variables are gone,
  `sudo -n -H -u _grovetool /usr/local/libexec/grove-toolchain <hash>` from `/` with the JSON on
  stdin. `_grovetool` is a fourth unprivileged user (UID 7462, no shell, home `/var/empty`, fenced
  off home networks and SSH like the job user); the installer is root-owned 0755, installed by the
  fleet startup script. A failure ends the step with exit 70 and the installer's output in the
  job's log. The printed directory goes to `$state/toolchain.dir`.
- **main** (`_grovejob`) reads `toolchain.dir`, requires it to be `/private/var/grove-toolchains/
  mise-*` with a `.complete` marker, and puts each line of its `paths` file first on `PATH`, only
  if the line lies inside that directory (anything else exits 70). It also exports `RUSTUP_HOME`
  (inside the directory, read-only to the job), `RUSTUP_AUTO_INSTALL=0`, `CARGO_HOME=$HOME/.cargo-grove`
  (in the job's own home, so not shared between jobs) and `GROVE_TOOLCHAIN_DIR`, and unsets `RUSTUP_TOOLCHAIN`. `env_json` is applied afterwards, as for
  any job.

See docs/OPERATIONS.md "Native toolchains on macOS".

### kind differences

| Kind    | Clone repo@ref | Artifact upload | `kill_timeout` |
|---------|:---:|:---:|---|
| `build` | yes | by the control plane: `grove sandbox run` on sealed pools, read from the finished allocation on shared ones | default (5s) |
| `agent` | yes | as `build` | `10m` — give a long-running coding-agent session time to shut down cleanly on cancel |
| `shell` | no  | no  | default (5s) |

## Testing without a Nomad server

`nomad job validate` needs a running server to resolve datacenter/region defaults against, which
isn't available in CI or a plain checkout. Instead, `nomadjobs_test.go` renders every
(kind × pool) combination through `text/template` directly and asserts the output contains the
expected job name, the `${meta.pool}` constraint, the right driver, and the shared contract
fields. Run it with:

```console
$ go test ./nomad/...
```

To manually exercise a rendered job against a real cluster once one exists:

```console
$ nomad job run <(go run ./cmd/render-job build linux)   # however grove ends up registering jobs
$ nomad job dispatch -meta requester=cli -payload script.sh grove-shell-linux
```

(`-payload` takes a path to a local file whose contents become `${NOMAD_TASK_DIR}/script.sh` in
the dispatched allocation.)

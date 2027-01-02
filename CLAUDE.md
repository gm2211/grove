# grove — repo conventions

grove turns Macs (and a Linux box) you already own into a private CI/agent cloud. See
[ARCHITECTURE.md](ARCHITECTURE.md) for the design; this file is about how the repo itself is
organized and how to work in it.

## NEVER store a login password

Never store, set up, or suggest storing anyone's login password: not the operator's, not a worker
user's (e.g. `argos`), not anywhere on disk, in a config file, a Keychain item you create, or an
environment variable. That includes auto-login setups and anything like the removed
`grove worker remember-login` (the wrapper deletes its old file). Do not run them, recommend them,
or write new code or docs that steer people to them. When something
needs a login (e.g. a macOS VM needing the worker user's unlocked login keychain), offer only
routes that keep the password out of storage, and state their cost: the Map's in-memory "Unlock
keychain" (redo after every reboot), logging the user in, or not using that feature. The
operator's standing rule, set 2026-11-11.

## Layout

```
cmd/grove/                 main.go — cobra entrypoint, calls cli.Execute()
internal/cli/               one file per command; each registers itself on cli.Root via init()
internal/config/             ~/.config/grove/config.yaml (CONTRACT — see below)
internal/orchard/            Orchard client interface + impl (github.com/cirruslabs/orchard fork)
internal/nomad/               Nomad client interface + impl (github.com/hashicorp/nomad/api)
internal/fleet/               fleet.yaml spec → desired VMs; reconciler
internal/dispatch/            JobRequest → parameterized Nomad job; status; logs
internal/server/              HTTP API (/api/v1/…) + embedded UI; token + Tailscale-identity auth
internal/tsauth/              Tailscale identity (tailscale whois on the peer address) → scopes
internal/secrets/             operator-set named job secrets (JobRequest.Secrets)
internal/provenance/          release build provenance: Sigstore attestation, built on main (self-update, Orchard download)
internal/pki/                 grove's Nomad CA: server, grove-client and per-VM node certificates (mTLS)
internal/gitauth/             operator-armed private-repo credential (see below)
internal/grant/               allow-list syntax (principal id, tag:<name>) shared by gitauth and secrets
internal/registryauth/        operator-armed registry pull login for Linux pools' images (see below)
internal/broker/              per-worker credential broker: placeholders in, real tokens out (see below)
internal/privatejob/          private jobs: sealed frames, take-once keys in memory, admission (see below)
internal/cutoff/              emergency kill switch: the cutoff record and the reconciler's gate (see below)
internal/compute/             GPU shape: what a worker advertises (labels), what a job asks (JobRequest.GPU), ranking offers (docs/GPU.md)
internal/cloudnode/           cloud nodes (docs/CLOUD.md): the control plane's outbound SSH tunnels, the node store (see below)
internal/gpunode/             a GPU node's own side (WSL2/Linux + NVIDIA): nvidia-smi report, Nomad identity checks and files (see below)
internal/nomadprobe/           the control plane's one-line test job on one VM's Nomad node, asked for by that VM's worker (see below)
internal/sshprobe/             the control plane's `tailscale ssh <account>@<worker Mac> true`, asked for by that worker (see below)
internal/signer/              holds the App Store Connect key and uploads listed apps built from merged commits (see below)
internal/localsock/           a Unix socket only chosen users of this Mac can talk on (the API's, the signer's)
internal/health/              rebuilds VMs / pauses Macs that keep losing sealed-pool jobs
internal/mcp/                 MCP server (stdio)
internal/tui/                 terminal look (lipgloss): tables, status colors, marks; prompts (huh: Confirm/Select/Input/Secret); plain off a TTY or with NO_COLOR
internal/conformance/         Go tests that pin the spec/ models to the real packages
internal/install/             role bootstrap planner + doctor checks (see below)
ui/                            Vite + React + TS SPA
images/                         Packer templates; images/formal-tools: Specify and its tools, pinned, for both images (docs/IMAGES.md)
nomad/jobs/                     parameterized Nomad job HCL
scripts/install.sh              curl | sh → brew tap + grove install
docs/                            INSTALL.md, OPERATIONS.md
spec/                            30 properties: Quint models, Lean proofs, CodeQL queries; spec/check.sh (see spec/README.md)
openspec/specs/                  the properties as OpenSpec requirements, linked to their models, theorems, Go tests and files
.ael/                            components and forbidden imports (AEL), with a negative control
formal/                          Specify: pinned launcher, policy, drift lock, baseline (see the last section)
lakefile.toml, lean-toolchain    the Lake project of spec/lean, at the root where Specify's gate and CI workflow expect it
```

**Contract packages** (`config`, `orchard`, `nomad`, `dispatch`, `fleet` *types*) define the Go
interfaces every other package builds against. Implementations may change; extend interfaces
additively — don't break the seam other in-flight work depends on.

## Adding a CLI command

One file per command under `internal/cli/`, registering itself on `Root` from an `init()`:

```go
package cli

import "github.com/spf13/cobra"

var fooCmd = &cobra.Command{
	Use:   "foo",
	Short: "...",
	RunE:  runFoo,
}

func init() { Root.AddCommand(fooCmd) }
```

Don't edit `root.go` to wire up a new command — it should only ever need new files added beside
it.

## `internal/install` — the role bootstrap planner

Everything that could touch the host (Homebrew, launchd/systemd, sudo, tailscale) goes through the
`Runner` interface (`Run(ctx, name, args...) (stdout, stderr string, err error)`) — never call
`os/exec` directly from step logic. `ExecRunner` is the real implementation; `FakeRunner` (records
calls, returns scripted results) is for tests. In a test binary `ExecRunner`
refuses `launchctl`, `kill`, `sudo` and the rest of `hostControl` (`runner.go`): the Mac running the
tests is often a live worker, and a test once restarted it on every run. Keep that guard. This is what makes `--dry-run` actually mean
"nothing happens", and what makes the planner testable without a real Mac.

- `BuildPlan(runner, opts, out) ([]Step, error)` assembles the step list for a role.
- Each `Step` has `Check` (idempotency test) and `Apply` (do the thing); `Privileged` steps only
  ever `Apply` for real when running as root with `--yes`. Otherwise `RunPlan` lists them as
  `[root]` and `RunRootSteps` (`root.go`) runs their `Root` texts as ONE script through ONE
  `sudo /bin/sh -e -c` (admin user, terminal and a yes, or `--yes` with cached credentials), or
  prints that script as a single heredoc block for an admin (`--no-sudo`, not an admin, declined).
  A `Root` text has no `sudo`, only absolute system binaries, every path through `shQuote`, never a
  secret, and anything to resolve (softnet's realpath) is resolved at plan time through `Runner`.
- `RunPlan` walks the list, never stopping early on a failed step, and returns the first error
  alongside the full per-step results.
- Templates (launchd plists, systemd units, Nomad/Orchard config) live in `render.go` as
  `text/template`s over typed spec structs — keep them deterministic (no map iteration order
  surprises; Go's `text/template` sorts map keys, so that's safe) so golden tests stay meaningful.
- A worker Mac's Orchard worker and credential broker are **LaunchDaemons that run as the
  installing user** (`daemon.go`), so they start at boot with nobody logged in and the install
  works from `su - <user>`. Like `hostfirewall.go`, the unprivileged install only *stages* each
  plist (`daemon-stage:*`, under `~/.config/grove/launchd`); one privileged `worker-daemons` step
  installs them root-owned into `/Library/LaunchDaemons` and loads them into the system domain.
  Keep it that way: every daemon plist carries `UserName` and never root, and `SessionCreate` (its
  own security session, so `tart run` never joins the console user's session) (`daemonPlist`,
  `Options.workerUser`; the install refuses a root user, and the printed command re-checks the
  root-owned copy is byte-identical to the rendered plist, by SHA-256, before loading it); never `launchctl bootstrap gui/…` for these;
  restart one with `restartDaemon` (SIGTERM its pid, KeepAlive does the rest), not `kickstart`.
  The installed plist is compared with what grove renders, never with the staged copy.
- The worker runs Tart only through the grove copy (`tartheadless.go`: `Grove Tart.app`, LSUIElement,
  ad-hoc signed with only the virtualization entitlement, first on the wrapper's PATH; the wrapper
  fails closed with exit 78). Never put Homebrew's `tart` ahead of it. Its shim (`groveTartShim`)
  deletes a leftover VM of the exact `orchard-*` name being cloned, never any other VM.
- Setup turns on Tailscale SSH (`tailscalessh.go`, step `tailscale-ssh`), so a Mac without Remote
  Login can still be reached and repaired with `tailscale ssh`. With the open-source tailscaled's
  socket (`/var/run/tailscaled.socket`) it is a privileged root step that PATCHes `RunSSH` through
  tailscaled's LocalAPI with only `/usr/bin/curl`; its Check reads the same prefs without root, so
  an already-on Mac asks nobody. Tailscale's macOS app (standalone or App Store) can't run the SSH
  server: that step is a skip naming the switch to Homebrew's tailscaled. A rootless install skips it
  too. It stores nothing and never needs a password; who may connect is the tailnet's SSH policy.
- A worker's secrets (Orchard bootstrap token, broker credential, registry login) are 0600 files
  in `~/.config/grove/credentials` (`credfile.go`: atomic write, refuses symlinks and foreign
  owners), because a boot-time daemon has no unlocked login Keychain. The Keychain items of an
  older grove are only a migration source. A secret never appears in argv, a plist, the wrapper's
  text, a step description or a log: the wrapper reads the files (`< file`, or `read` into
  `TART_REGISTRY_USERNAME`/`TART_REGISTRY_PASSWORD`). `daemon_test.go` asserts it. The registry
  login is fetched from the control plane at start instead when it holds one covering the worker's
  VM images (see `internal/registryauth`); the file is then only the fallback.
- The worker user's login password unlocks its keychain (macOS VMs need it) one way only, into the
  worker daemon's own session, never stored: typed into the panel (`POST /workers/{name}/unlock-keychain`:
  control-plane memory, then the broker's `GET /broker/entries` answer, then the FIFO
  `credentials/keychain-unlock.fifo` that only the wrapper reads, then `security -i` on stdin).
  The wrapper deletes `credentials/login-keychain`, an older grove's stored password, unread.
  Keep it that way: never a new route for a broker credential (spec S5), never a file or log on
  the way, and `DeliverKeychainUnlock` writes only into a FIFO this user owns.

Adding a step: add it to the relevant `build<Role>Steps` function in `worker.go` /
`controlplane.go` / `client.go`, keep `Check`/`Apply` going through `Runner`, and add a
planner test in the matching `_test.go` asserting the FakeRunner sees (or doesn't see) the
commands you expect.

## `internal/gitauth` — private-repo sourcing

Grove clones public repositories with no credentials at all. Private ones need a token, and the
only way one exists is an operator arming it at runtime through the control plane (`grove github
enable`, `PUT /api/v1/github/sourcing`) — there is no config.yaml key and no environment variable
for it, deliberately.

- `gitauth.Store` persists the armed credential (mode 0600, atomic rename, next to `devices.json`)
  and answers `TokenFor(repoURL)`. It is the `dispatch.Options.RepoAuth` implementation.
- `grove serve` builds ONE store and hands the same pointer to both the dispatch service and the
  HTTP server, so arming/disarming takes effect on the next dispatch with no restart.
- A shared pool's VM never holds the token. Its build/agent dispatch PAYLOAD (`grove-payload/1`,
  token line, script) carries a placeholder; the token goes into the broker registry as that
  job's `github` entry (`clonePlaceholderKey` on the record, so UpdateCredentials keeps it), and the
  worker's broker swaps it in on the way to github.com, and only for git's read-only fetch of that
  job's repository (`broker.Entry.CloneRepo`, `internal/broker/clone.go`: an allow-list of
  requests, so no push and no API call; the armed token can often write this very repository,
  whose main every machine installs). Never mint a clone entry without `CloneRepo`. The `source` task clones through the broker
  (`http.proxy`, `http.sslCAInfo` with the broker's CA, as `-c` options, since sudo drops the
  environment) and fails closed on a VM with no broker; the macOS fence lets `_grovesrc` reach the
  broker. Only a sealed pool (no broker) or a host the broker doesn't serve (GitHub Enterprise)
  gets the token itself in the payload. Only the job's `source` prestart task receives the
  payload: it clones, then deletes it, so the caller's script never sees either in its env, argv
  or files. Never put the token in `env_json` or any dispatch meta (every task sees those), onto
  `Job.Request.Env`, into the on-disk job history, or back out of the API (`Status` carries only a
  fingerprint). Keep it that way — `internal/dispatch/repoauth_test.go`,
  `nomad/jobs/nomadjobs_test.go` and `internal/server/handlers_github_test.go` assert it.
- Arming always names repositories (`--repo owner/name` or `owner/*`); an empty scope covers
  nothing.
- A dispatch scope is not enough to get the token: every worker Mac holds one, and a worker can
  read its own VM. `Store.TokenFor(repo, caller)` gives it only to an operator or a principal on
  the armed `Allow` list (`--allow`, the `internal/grant` syntax named secrets use; empty means
  operators only). The caller is `JobRequest.Caller`, set only by `handleSubmitJob` from the
  authenticated principal (`json:"-"`, not kept on the record); the zero caller gets nothing, and
  there is no caller-less way to ask. A refused submitter's job is dispatched with no token, never
  rejected, so it can't probe what is armed. Redispatch reuses the first dispatch's payload and
  never asks again.
- Nothing is armed forever: `Enable` always sets an expiry (`DefaultTTL` 24h, `MaxTTL` 30 days).
  An operator may arm it with `--renew gh`: `grove serve` then swaps in the token `gh auth token`
  prints for its own user at half-life (`Store.Renew`, `internal/cli/serve_github_renew.go`),
  keeping repos, allow list and TTL. Renewal never arms: only an enabled, unexpired credential
  armed to renew is touched, and the token goes from gh's stdout to the store, never argv, env,
  a file or a log.
  The one exception to both rules is a version 1 `github.json` (`adoptLegacyLocked`): any
  submitter, for at most `LegacyGrace` (24h) after first load, warned in `Status` and the log.
  Never widen it, and never write a state without `Version: stateVersion`.
- Only `https://` repo URLs match: a token does nothing for an SSH remote, so handing one over
  there would be a leak with no upside.

## `internal/registryauth` — pulling private job images

Linux jobs run in containers the VM's docker pulls (the pool's `runnerImage`, a job's environment
image). A private image needs a login, which exists only when an operator arms one at runtime
(`grove registry pull enable`, `PUT /api/v1/registry/pull`); no config.yaml key, no environment
variable. Same discipline as `internal/gitauth`:

- `registryauth.Store` persists it (0600, atomic rename, `registry-pull.json` next to
  `devices.json`; symlinks and foreign owners refused through `internal/secfile`). `grove serve`
  builds ONE store for the HTTP API, the dispatch service (`Resolver`, tag resolution) and the fleet
  reconciler (`Options.RegistryPull`, enrolment). `Status` and the API carry a fingerprint, never
  the token. Arming always names repositories.
- The token has exactly three destinations (the third is the worker Mac's host-side pull, below): the Docker `config.json` that `Reconciler.Enrol` writes
  to `/etc/grove/registry/config.json` on a Linux VM (root, 0600, over Orchard exec, **stdin only**:
  the payload's registry line, base64), and the `Resolver`'s requests to the registry it was armed
  for (never another host: a token realm outside the registry host, or plain http, is refused;
  redirects are never followed). Never argv, a VM spec or planned spec, a startup script, a log, an
  API response, `env_json`, dispatch meta or payload, or the job record. The job spec has no
  `auth` (`nomad/jobs/nomadjobs_test.go`). `spec/codeql/RegistryTokenLeak.ql` and the coverage row
  assert it.
- A worker Mac's Orchard worker pulls the pool's Tart image on the HOST before any VM exists, where
  the broker never sees it. `Store.LoginForVMImages` gives the login to the worker through the
  broker credential's existing answer, `GET /broker/entries?vmImagePull=1` (spec S5: no new route;
  the plain poll never carries it): only to that worker's own broker-scoped, machine-bound
  credential (never a job, VM, device or operator identity), only when every VM image of the
  pools that select it (`fleet.Spec.VMImagesFor`, Orchard's labels for the worker) is on the armed
  registry host (Tart presents `TART_REGISTRY_*` to any host; a name with no "/" is a
  local VM name Tart clones without a registry, so it is ignored; any other name without a
  parsable registry host, e.g. "internalreg/foo", withholds the login) and at least one is in scope. The
  worker wrapper runs the hidden `grove broker pull-login`, which prints user and token on stdout
  into a pipe the wrapper `read`s, and exports `TART_REGISTRY_*` only into the Orchard process.
  The tart shim (`groveTartShim`) asks again before a pull or a clone from a registry, reads the
  two lines from a command substitution (never a here-document) and exports them to that one tart:
  never a file, argv, plist, wrapper text or log (the wrapper writes only the non-secret
  `registry-source` marker `grove doctor` reads). The legacy 0600 `credentials/registry` file is a
  fallback only. `grove registry pull scope --add/--remove` (`PATCH /registry/pull`, operator-only,
  unknown fields such as a token refused) edits repos without the token.
  `internal/server/handlers_broker_vmpull_test.go` and `internal/install/workerwrapper_registry_test.go`
  assert it.
- A VM gets a login only when its pool's `runnerImage` or `environments.allow` names a repository
  in scope (`Store.PullConfig`); otherwise `{"auths":{}}`. The file must always exist because the
  docker plugin points at it, so the startup script creates an empty one (`O_EXCL`, never clobbering
  an enrolled one). Enrol keeps the pushed config's fingerprint and re-pushes only on change.
- Nomad **replaces** a later `plugin "docker"` block's config instead of merging it. The startup
  script therefore writes the complete block (`linuxDockerPluginBlock`) to `grove-docker.hcl`; never
  an `auth`-only drop-in, which would re-enable volume mounts. A test keeps the block equal to
  `images/linux-worker/files/client.hcl`.
- `dispatch.Service.Submit` pins an `environment.image` tag (`pinEnvironment`) before anything else
  reads it: allowed repository first, then `ImageResolver.ResolveTag`, then the usual digest
  validation. A failure rejects the job naming the image; never fall back to the tag.
  `internal/dispatch/environment_tag_test.go` and `internal/registryauth/resolve_test.go` assert it.

## Nomad mTLS and client introduction

Only the control plane may tell a node what to do, so only nodes grove created may join Nomad.
The control-plane install creates grove's CA (`internal/pki`, under `~/.config/grove/nomad/tls`)
and runs Nomad with mutual TLS on RPC and HTTP and `client_introduction { enforcement = "strict" }`.
A shared VM's spec carries only the CA. Once it runs, `Reconciler.Enrol` (`internal/fleet/enrol.go`,
called every `grove serve` tick) pushes in, only for a VM on a worker Orchard lists, that its pool's
selector matches and that Plan wouldn't block (spec S3), over Orchard exec with the secrets on stdin, its own
24-hour client certificate (`pki.CA.IssueNode`, renewed after 12 with a SIGHUP) and, until it
registers, an introduction token bound to its name and its pool's Nomad node pool; the pool's jobs
are pinned to that node pool. The control plane's own sandbox-host client is a separate agent for
the same reason. A VM's Nomad ACL token is read-only (`grove-node-read`): the control plane drains
nodes (before deleting a VM, before its TTL), and `Reconciler.RollCall` (`internal/fleet/rollcall.go`)
drains every live node that no Orchard VM accounts for, that shares its VM with another node, or
that sits outside its pool's node pool. Drain, never purge: a purged live node re-registers. Keep it that way: never put a node key or an introduction token into a VM spec
or onto an exec's argv, never render a Nomad config without the `tls` block, never let a client
register on a certificate alone, and keep `internal/install/nomadtls_integration_test.go` (real
Nomad, run in CI) proving that a client with no TLS, another CA's certificate, no introduction
token, or a token for another node pool is refused, and that a renewed certificate is what a
reloaded client handshakes with. Details: docs/OPERATIONS.md "Nomad mutual TLS and client introduction".

## GPU nodes — keep it that way

A cuda pool (`gpu: {backend: cuda}`) has no VMs: approved GPU nodes (a WSL2 distro on a Windows PC
from `scripts/install-windows.ps1`, or any Linux box, `grove gpu-node setup`) run their own Nomad
client in its node pool. The join (`gpuNode: true`) issues a bound broker credential of role
`gpu-node` (`AccessStore.IssueJoinedBoundRole`); its poll of `GET /broker/entries` (spec S5, no new
route) carries the GPU report in and the Nomad identity out (`?nomadNode=1`,
`fleet.GPUNodeEnroller`: a one-day certificate, an introduction token only while unregistered).

- A GPU node's poll never gets job entries, a keychain password or a registry login
  (`handleBrokerEntries` answers it first). A cuda pool is `NoBroker`: `credentials` are refused
  at submit and no clone token is handed out. Never mint a broker entry for it.
- The node writes only what `gpunode.Validate` accepts (plain names, `ip:4647` servers, a key
  matching a certificate that chains to the CA), never through a symlink, 0600 in a 0700 dir.
  Nomad there has `tls` on RPC and HTTP with `verify_https_client` (WSL shares 127.0.0.1 with
  Windows), docker as the only driver (no raw_exec), no volumes or privileged, runtimes runc and
  nvidia only, and the Linux VMs' DOCKER-USER fence. The unit starts only once grove-node.hcl
  exists, so Nomad never runs without TLS.
- The roll call (`Options.GPUNodes`) keeps one node per approved name in the cuda node pool and
  drains the rest; the cutoff drains every node with `grove_gpu_node` meta or an approved name.
  `spec/quint/enrol.qnt` `noAttackerInGPUPool` models it.
- The Windows keep-alive is a logon scheduled task: never a stored password or auto-login.
  Every download is pinned (Ubuntu rootfs by SHA256SUMS, Nomad and the plugin by SHA-256, the
  NVIDIA apt key by fingerprint).

## Cloud nodes — zero trust, keep it that way

A cloud pool (`cloud: {}`, docs/CLOUD.md) has no VMs: rented Linux machines run its jobs and grove
trusts them with nothing. `grove cloud add` (control plane, edits `cloud-nodes.json` under a flock)
pins a node's SSH host key by the fingerprint the node printed; `grove serve` (`internal/cloudnode`
`Manager`, `internal/cli/serve_cloud.go`) dials OUT to each over SSH as `grove`, pushes its Nomad
identity on the session's stdin (`fleet.GPUNodeEnroller.CloudIdentity`: only into a pool that is a
cloud pool in fleet.yaml now) and asks its sshd to listen on the control plane's Nomad RPC address,
which `grove cloud-node apply` aliases on the node's lo.

- Never ingress: nothing on a cloud node may open a connection toward the operator's machines, and
  a node never joins the tailnet. The tunnel carries a connection home only when its first byte is
  Nomad's RpcTLS (0x04), and only to the configured Nomad RPC address. Never widen it (no broker,
  no HTTP, no Orchard, no address the node picks). `internal/cloudnode/tunnel_test.go` asserts it.
- The node's `grove` account: no password (`*`, never a stored or set one), root-owned home and
  `authorized_keys` (`restrict,port-forwarding,permitlisten="*:4647",command=...`), sshd `Match User
  grove` with `AllowTcpForwarding remote` and no TTY, sudoers for exactly
  `/usr/local/bin/grove cloud-node apply` (checked with `visudo -cf`). `apply` reads at most 64 KiB
  of identity JSON from stdin, never argv, and aliases only plain unicast IPv4.
- A cloud pool is `PoolConfig.Untrusted` (and `NoBroker`): never placed or fallen back into, its
  jobs never fall back out, `credentials` and named `secrets` are refused at submit, no clone token
  is asked for, and the record carries `Untrusted`. `internal/dispatch/untrusted_test.go` asserts it.
- The cutoff closes every tunnel and marks every node severed (`Options.CloudNodes`, first after
  the record) and drains nodes by name or `grove_cloud_node` meta; only `grove cloud add` brings one
  back. The roll call keeps one node per live cloud node name in its pool (`machineNodePool`).

## macOS guest admin password

Tart's macOS images boot with `admin`/`admin`, a passwordless sudoer, so a job that knows the
password is root. Every macOS VM therefore gets its own random admin password, generated right
before `CreateVM` (`internal/fleet/guestpassword.go`, the `@GROVE_GUEST_PASSWORD@` placeholder,
like intro tokens: a planned spec never holds one). The value goes into the VM spec's `Password`
and into the startup script's first block. That block sets it via `dscl` stdin, never argv, and
fails closed if `admin`/`admin` still works. Every macOS guest also locks down before any job
(`internal/fleet/lockdown.go`): su and login gated to admin-group callers (pam_group), the job
users kept off SSH (pf), and `system.privilege.admin` denied. A worker that doesn't advertise
`guest-password-rotation` (the gm2211/orchard fallback to the image password) gets no macOS VM:
the pool is reported blocked there and any existing VM is deleted as unsafe. Keep it that way:
never put the password on a command line, in the API or in a planned spec. Details:
docs/OPERATIONS.md "The macOS guest's admin password".

## `internal/secrets` — named job secrets

Same discipline as the private-repo token: a value is set only by an operator (`grove secret set`,
value from stdin or an env var, never argv), lives only in `secrets.json` (0600, atomic rename),
and reaches a job only through that dispatch's PAYLOAD (`grove-payload/2`: token line, one line
holding base64 of the secrets' JSON, script; `internal/dispatch/payload.go`). Never `env_json` or
any other dispatch meta (every task sees those; `env_json` holds only the caller's `Env` and
credential placeholders), never on `Job.Request` (which keeps the names), never in the job
history, never in an API response (`Secret` carries a fingerprint). Keep it that way:

- build/agent: only `source` receives the payload. It writes the secrets line to
  `$state/secrets` (0400, created exclusively, in `finish`, only when the job will run; on macOS
  handed to `_grovejob` with the rest of the state directory), and `main`'s run.sh exports them
  and deletes the file before the caller's script starts. A file it can't read or delete fails
  the job; never run the script without its secrets.
- shell: `main` is the payload's only reader and parses the frame itself (a shell script may not
  start with `grove-payload/`). Sealed pools: `grove sandbox run` reads the payload
  (`sandbox.Request.ApplyPayload`) and the secrets enter the VM only in the bundle's `env.sh`.
- The export goes through `jq` `@sh` and `eval`, like `env_json`; never interpolate a value into
  shell text any other way. Version 2 is sent only for a job that names a secret, and every
  reader still takes version 1 and a bare script.
- A redispatch reuses the payload it reads back; `secretsOutOfMeta` moves the secrets of a job an
  older grove dispatched out of `env_json` first. `Submit` refuses a payload over Nomad's 16 KiB.

Authorization (who may name which secret) is checked in `internal/server` where the principal is
known; `internal/dispatch` only resolves. `internal/dispatch/secrets_test.go`,
`nomad/jobs/secrets_test.go`, `internal/sandbox/secrets_test.go`,
`internal/secrets/secrets_test.go` and `internal/server/tailscale_auth_test.go` assert it.

## `internal/broker` — jobs never hold a real credential

A job gets placeholders (`gph1_` + 256 random bits); the broker on its worker swaps them for real
tokens on the way to a fixed set of upstreams and masks the tokens on the way back. Keep it that way:

- The hosts a kind's token may go to are fixed in code (`kindHosts`), never configured.
- Swap only in `Authorization` and `x-api-key` (`injectHeaders`), never in a body, URL or other
  header: anything else lets a job make an upstream store or echo the token.
- Never swap a token into a request on the request policy's list (`kindRoutes`, `internal/broker/policy.go`,
  fixed in code like `kindHosts`): routes that mint, plant or reveal a credential, or change who may
  sign in (Terraform authentication tokens, Cloudflare token create/roll, GitHub SSH/deploy keys,
  hooks, runner tokens, secrets, collaborators, branch protection and their GraphQL mutations, the
  Anthropic/OpenAI admin APIs, Render env vars). The stripper masks only the original token, so a
  credential the upstream mints would leave unmasked. The matcher reads the decoded, case-folded,
  cleaned path, refuses a write with a double escape, dot segment or `//`, re-encodes a GraphQL body
  it checked, and the proxy strips method-override headers. `policy_test.go` keeps the bypass cases.
- Never follow redirects, never add HTTP/2 or protocol upgrades on intercepted hosts, and never
  pass on a response the stripper can't read (an unrequested `Content-Encoding`).
- Tunnels and plain HTTP go through `Dialer`, which dials only public IPv4 addresses it resolved
  itself, and never one of this Mac's own addresses or a network an interface of it is on
  (`Dialer.Local`; a failure to list them refuses everything). Never IPv6: the Mac's own global
  IPv6 address is "public", and a job can learn it from any what-is-my-address service.
- Entries are in memory only, on both sides (`Registry`, `Store`), with a lease. An update of
  `grove serve` passes them on in memory (spec B2), sealed first so none is added after the copy. Only a
  credential whose single scope is `broker` reads `GET /broker/entries`, and only its own worker's.
- A placeholder works only from its job's VM (spec S8). The control plane sends the VM's name;
  the worker's broker resolves its bridge address on every sync (`Syncer.bind`, `TartSources` in
  `source.go`: `tart list`/`tart ip` through `Runner`, on the Grove Tart shim by absolute path) and
  installs the entry with that `Source`. Never install an entry it couldn't bind (no VM name, no
  address yet, an ambiguous one), never trust a `Source` from the control plane, and never let
  `Store.Lookup` treat a missing `Source` as "any address".
- In `internal/dispatch`, a `JobRequest.Credentials` token goes only into the registry: never
  `env_json`, the payload, the stored `Job.Request` (kind and env only) or an API response.
  `internal/dispatch/credentials_test.go` asserts it.
- Only join approval issues a `broker`-scoped credential (`AccessStore.IssueJoinedBound`; `Issue`,
  so `POST /access/devices` and `grove access issue`, refuses the scope: the operator token must
  not mint the credential that reads jobs' tokens), bound to the joining machine's verified
  address and Tailscale node (`Binding`); `GET /broker/entries` refuses it from anywhere else
  (`brokerPeerAllowed`), and a join under an existing worker's name from a machine its credential
  isn't bound to needs `grove join approve --replace` (`joinReplaces`), and so does one from the
  worker's own address while its broker polled in the last 5 minutes (`brokerPolls`: the address
  names the machine, not who on it). The control plane's own
  worker gets its credential through a `brokerOnly` join (`internal/cli/install_broker.go`), never
  another route. `internal/server/broker_binding_test.go` asserts it.
- A VM trusts the broker CA it fetched at boot. The broker sends when it made that CA on every
  sync (`server.BrokerCAMadeHeader`, a time, never a key; only from a bound credential), and Plan
  rebuilds an idle shared VM that booted before it (`fleet.BrokerCAs`, `staleBrokerCA`): never ask
  the operator to recycle VMs after a CA change, and never delete a busy one for it.
- The broker's own credential comes from join approval (`handlers_join.go`) and lives in a 0600
  file under `~/.config/grove/credentials` (`config.ResolveBrokerToken`; the login Keychain item
  of an older grove is only a migration source and read fallback), never in arguments or the
  LaunchDaemon plist (`internal/install/broker.go`); `/healthz`, which job VMs can reach, says
  only the entry count and whether the last sync worked.

- The broker's port also relays a shared Linux VM's Nomad RPC (`internal/broker/nomadrelay.go`),
  for a Mac whose network doesn't carry its VMs' NAT to the control plane (a Tailscale app that
  takes only the Mac's own connections): a connection whose first byte is Nomad's RpcTLS (0x04)
  is spliced to the control plane's Nomad RPC, ip:port 4647 only, resolved by the worker from its
  own config (nomad.url, else the server), never chosen by the connection. It is a byte relay, so
  the client's mutual TLS runs end to end and the broker sees no key. Enrol's guest script adds,
  once `GET /nomad-relay` answers `grove-nomad-relay/1`, one NAT rule in the guest's OUTPUT chain
  sending port 4647 to the gateway's broker port (the Nomad client swaps its configured servers for
  the advertised ones, so the address alone can't point it at the relay). It reaches nothing a VM
  can't reach directly through the host firewall's Nomad pass; keep it that narrow.
  A macOS guest (pf can't NAT its own output) gets the same relay only when its direct connection
  fails: Enrol (`nomadRelayMacGuestScript`) aliases the control plane's Nomad IPv4 onto the guest's
  `lo0` and launchd hands port 4647 there to `/usr/bin/nc <gateway> 3128`, as `nobody`. The pf fence
  must keep blocking the job users from that address on loopback too.

- The broker poll's answer also carries this worker's own not-joined VMs (`BrokerEntriesResponse.NotJoined`: names, times, the last Nomad error, never a credential; only to a bound credential, only that worker's), which the broker writes to `not-joined.json` beside `registry-source` for `grove doctor`'s `vms-joined` check (spec S5: no new route).

- The poll also carries this worker's own VMs with their Nomad readiness (`BrokerEntriesResponse.VMs`) and the answer to a request the worker made (`Rejoin`), both only to a bound credential and only that worker's (spec S5: no new route). A worker-to-control-plane request rides the `Grove-Worker-Request` header (`rejoin=<32 lowercase hex id>`, strict parse, anything else ignored) from a 0600 request file (`credentials/worker-request.json`, `install.WriteWorkerRequest`) that only the broker reads and deletes once the answer carries its id; `grove doctor --fix` and `grove worker verify` write it. The control plane keeps each worker's last few answered ids (an answered id never runs again) and rate-limits one rebuild request per worker per 10 minutes (`fleet.RejoinRequests`); the reconciler then rebuilds a snapshotted not-joined VM once, only if it booted before the request, only while idle and never a sealed pool's (`Reconciler.rejoinRebuild`). The request names no VM and carries no code. Never widen it to a request that picks a VM, a version or a command.

`internal/broker/proxy_test.go` drives the whole path end to end; keep its refusal cases passing.

## The worker Mac's VM firewall

`internal/install/hostfirewall.go` renders the `com.grove.pf-vm` LaunchDaemon. It loads the pf
anchor `com.apple/grove-vm`, which lets VMs on vmnet's bridges reach only DHCP, DNS, the broker
(3128) on the gateway, and Nomad RPC (4647) on the control plane's address. Installing it is a
privileged step, printed for an admin. Keep it that way:

- The Nomad RPC pass names addresses, never `any`: the control plane's, resolved at plan time
  through `Runner` (`resolveNomadTargets`: `nomad.url` in this user's config.yaml, else the grove
  server, else the Orchard controller; `self` when that is this Mac). A name that does not resolve
  fails the step and the doctor check; never fall back to any address.

- The plist carries its whole loader inline and runs only `/bin/sh` and `/sbin/pfctl`: a root job
  must never run anything this user or Homebrew could rewrite.
- The install check and `grove doctor` compare the installed plist with what grove renders,
  never with the staged copy.
- Every pass comes before the block. `hostfirewall_test.go` loads the anchor on the macOS CI
  runner's real pf (`GROVE_PF_TEST=1`).
- A shared pool gets no VM on a Mac that says its firewall is missing (`fleet.VMFirewalls`,
  `vmFirewallBlock`): the broker reports `install.VMFirewallState` on its poll (`Grove-Vm-Firewall`,
  spec S5: no new route; only a bound worker credential is heard, only "loaded" or "missing"). The
  state is whether an anchor is loaded, never whether its rules are this release's, and "missing"
  needs two checks in a row, so a release or one odd answer never empties the fleet. A worker that
  has said nothing is not blocked; a busy VM is never deleted for it. Keep it that way; never add a
  flag that lets a shared pool run without the firewall.

## The root helper — an admin types a password once

`internal/install/roothelper.go`, `pfgrammar.go`, `internal/cli/root_helper.go`: `sudo grove
root-helper install --user <worker user>` installs `com.grove.root-helper` (root, under
`/Library/Application Support/grove/root-helper`). The worker user's grove writes a request into
the helper's `inbox/`; the helper validates it and does it, and writes `status.json`, which the
user's install step and `grove doctor` read. With a helper, `host-firewall` (and, with a version 2
helper, the worker daemons and keep-awake) is an ordinary step. Keep it that way:

- The helper never runs new code. Its binary is copied once from the admin's grove (refused when
  the worker user can write it or a directory above it) and never self-updates: every release is
  built from main, and a worker user may hold a GitHub login that can put commits on main, so a
  root process that trusts "a verified release" trusts that user. A new kind of root step means a
  new request version and an admin reinstall, never a helper that fetches code.
- A request is data inside a fixed grammar (`ValidateVMFirewallRules`: vmnet bridges only, pass and
  block only, no rdr, nat, route-to, anchor, load, set, include or table file), chosen so the worst
  it can do is loosen the fence around the user's own VMs. Never widen the grammar under the same
  version; `pfgrammar_test.go` keeps today's rules inside it.
- Operators reach it through `grove doctor --fix`, the one command. Run by a non-admin worker user
  it does the user's own fixes, then (`EscalateAsAdmin`) verifies this release (checksums and
  provenance), asks an admin's password through `su`, and as that admin downloads the archive into
  an admin-only temp dir, checks it against the verified SHA-256 and runs `sudo ./grove doctor --fix
  --worker-user <user>`. As root (`install.FixAsRoot`) it refuses a grove that user can write,
  installs or updates the helper and runs the other pending root steps. Never send the operator a
  script, a pasted block or a `root-helper` command.
- The helper reads `inbox/request.json` only as a regular file the configured uid owns, with
  `O_NOFOLLOW`, size-capped, strict JSON. It runs pfctl with fixed arguments and the rules on stdin,
  keeps the last rules that loaded and goes back to them, and never echoes a request into its
  status.
- Request kinds: version 1, the VM firewall's rules. Version 2 (`roothelperv2.go`; the helper
  accepts both, status `accepts: [1,2]`, and a v2 request carries no firewall): the worker's two
  LaunchDaemons, their retirement, and `keepAwake: true` (`pmset -a disablesleep 1`, nothing else).
  The allowlist is exactly `com.grove.orchard-worker` and `com.grove.broker`; the control plane
  stays login-based. The helper renders every plist itself (`renderHelperDaemonPlist`, one fixed
  template, XML-escaped request text): `UserName` is the configured user, never from the request;
  the request holds only `program`, `args`, `env` (`[A-Z_][A-Z0-9_]*`, never `DYLD_`/`LD_`) and
  `workingDir` (inside that user's home). Never add a field that carries a plist, a Label outside
  the allowlist, a UserName, GroupName or any launchd key, and never a log path: the logs are
  `/Library/Logs/grove/<user>/<name>.log` (`helperLogPaths`), in a directory only root can change,
  created by root with `O_NOFOLLOW` and then chowned to the user. The helper never writes or removes
  anything under the user's home; the user's grove removes its own LaunchAgent plist
  (`retire-launchagents`). A daemon already installed and loaded as asked is left running, because
  the helper repeats the last request every five minutes.
- Version 3 (`roothelperv3.go`, `inbox/tailscale.json`, status `tailscale`, `accepts: [1,2,3]`):
  update this Mac's Tailscale. The request is only `{version: 3, id}` (32 hex); an id already
  answered is never run again. The helper finds everything else as root: the standalone app gets
  the pkg pkgs.tailscale.com's own index names, installed only when `pkgutil --check-signature`
  shows `Developer ID Installer: Tailscale Inc. (W5364U7YZB)` as the leaf, Apple Root CA and
  notarization, and only when newer; Homebrew's `homebrew.mxcl.tailscale` gets `brew upgrade
  --formula tailscale` through `sudo -u <prefix owner>` (never brew as root, never the prefix's code
  as root) with the old keg kept, then a kickstart, and the old keg back if the new tailscaled
  doesn't run; the App Store build is refused. Tailscale's signature, not the worker user, is what
  makes that code trusted, which is why this is not "a helper that fetches code". Never let the
  request name a version, URL, path or package. The control plane asks through the broker poll
  (`UpdateTailscale`, spec S5: no new route), only when no job uses the broker
  (`internal/server/handlers_tailscale.go`, `internal/cli/tailscale_update_loop.go`).
- `FixAsRoot` also installs the grove shim (`groveshim.go`, root-owned `/usr/local/bin/grove`) so
  plain `grove` works from every account on a worker Mac. It runs the worker user's grove only as
  the worker user (directly for that account, `sudo -u <worker> -H` for any other, root included),
  never as anyone else, since that user can rewrite it; its text names only the account, its home
  and the broker's grove, and it never replaces a grove at that path that isn't its own. Keep it
  that way (`groveshim_test.go`).
- With a v2 helper (`RootHelperAcceptsV2`; `Options.NoRootHelperV2` turns it off for `FixAsRoot`,
  which is root already and runs the same steps as root script), `worker-daemons`,
  `retire-worker-daemons` and `disable-sleep` are ordinary steps that submit a request and wait for
  the status that carries its SHA-256; their check accepts the helper's plist or the admin-installed
  one. `AutoRootless` is false, and a `worker.rootless` in config.yaml gives way to daemons unless
  `--rootless` is on the command line. With a v2 helper grove never prints a root block, "as an
  admin" or `grove setup --user`; without one it says once: an admin runs `sudo grove doctor --fix`
  (`RootHelperNeededHint`). `softnet-root` and `retire-other-user-stacks` are not covered.

## An overloaded Mac — keep it that way

`internal/fleet/hostload.go`: a worker's broker reports its Mac's load, swap and memory pressure
(`Grove-Host-Load`, spec S5: no new route, only a bound worker credential is heard, strict parse) and
`HostLoads` decides, on the control plane. While a Mac is overloaded, Plan and the autoscaler keep
shared pools off it as if it were snoozed (`overloadBlock`): idle VMs go, a busy one is drained, never
deleted under its job. Never set Orchard's pause bit for it (that needs a reason in `pauses.json`).
`workersWithVMs` shows it as paused to the job checks and the rollout: a Mac with no VMs on purpose
must not look like a grove that broke it (F3 would go back a version). Its jobs wait, bounded by
`overloadWait`, never fail as unplaceable.

## Self-update — nobody upgrades grove by hand

`internal/install/selfupdate.go` and `internal/cli/self_update.go`: `grove serve` and the broker
install newer releases by themselves (`runAutoUpdate`) and restart. Keep it that way: nothing is
installed unless the archive matches the release's `checksums.txt`, its build provenance verifies
(`internal/provenance`: a Sigstore attestation, checked offline against the embedded trusted root,
that the release workflow of this repository built these bytes on a GitHub-hosted runner from a
commit on `main`; a hand-pushed tag's commit must also be on `main`, asked of GitHub) and the new
binary reports the expected version. No flag, config key or environment variable skips the
provenance check, and a failure to fetch or verify it means no update, never an unverified one. The
Orchard binary a worker downloads goes through the same `fetchReleaseAsset`. Never while a job is pending or running, except that `grove serve`, after
waiting 30 minutes for such a moment, hands its in-memory broker entries to the next process
(`internal/cli/serve_handover.go`, spec B2: a pipe to the process it execs in its own place; never a
file, a log, an argument or the environment, and never with a private job or a join request around); never through sudo or into a path this user doesn't own (Homebrew's is left to brew);
never a development build. Never tell the operator to upgrade a machine by hand when this covers it.
An operator can ask a worker to update now (`POST /workers/{name}/update`, `/fleet/update`,
`internal/server/handlers_update.go`): the request rides the broker's existing poll (spec S5, no new
route), names no version and carries no code, so it only makes the worker do its own verified
update sooner. A Homebrew grove its user can't upgrade goes to `install.UserGroveBin`, which
`groveExecutable` then prefers. Keep it that way: never let the control plane choose a version, URL
or binary for a worker.

## Image holds — a pool never goes down for a bad image

`internal/fleet/imagehold.go`: `grove serve` keeps a pool on the last image a VM of it ran while
the image it names can't be pulled (`ImageHolds`, `images.json`), retries the named image on a
growing interval and switches back by itself. Keep it that way: a failure to get an image must
never need the operator to edit fleet.yaml to get the pool's jobs running again, only `Observe`
writes the store (Plan reads it), and it holds image names and Orchard messages, never a
credential. `internal/fleet/imagehold_test.go` asserts it.

## Lost jobs and workers coming and going — keep it that way

Macs leave and rejoin (sleep, reboot, unplugged); a shared pool's job on one is grove's to rerun,
never Nomad's (`internal/dispatch/reschedule.go`, spec S23/L11, `spec/quint/reschedule.qnt`).

- Nomad 2.0.7 replaces a lost allocation even with `reschedule { attempts = 0 }`. build, agent and
  shell keep `disconnect { replace = false, lost_after = "24h" }` (`nomadjobs_test.go` asserts it),
  so a lost VM's allocation stays `unknown` with no replacement; grove calls it lost after
  `DefaultUnknownGrace`.
- `decideLost` is the only verdict: at most `MaxAttempts` runs (evictions free), `retryLost`
  respected, quarantine on `QuarantineMachines` machines after the script started, or on the first
  such loss of a job whose `poisonFingerprint` was quarantined within `PoisonMemory`. A loss on an
  unnamed machine or before the script started never quarantines. Change the model with it
  (`TestDecideLost_MatchesModel`).
- Every path that ends a lost job stops its Nomad job first and stays non-terminal if the stop
  fails; a rerun goes through `redispatch` (old copy purged) with no pin to the lost worker.
- A shared pool's losses rebuild VMs in `internal/health` but never pause a Mac.
- Placement names no Mac: a pool runs on every online, unpaused worker its `workerSelector` (a
  capability, never a host) allows and that can get its image (`placement` in
  `internal/fleet/reconcile.go`, used by Plan and autoscale alike; `ImageHolds.Missing` learns, per
  worker, an image that failed there while it runs elsewhere or is a local Tart VM, and retries on
  a backoff). A VM left off its placement is kept while `JobLoad.Busy`, never deleted under its
  job. Enrol (S3) checks only the hard selector. `Spec.Warnings` flags a `host:` in
  `workerSelector`; `preferWorkers` is ignored, with a warning. Never add a way to pin a pool. The test job (`internal/nomadprobe`, S25) is the one job pinned to a
  node and is not placement: the control plane picked that node for a VM it listed itself.

## One job, one watched copy — keep it that way

A job is one record (jobs.json) naming one Nomad copy (`NomadJobID`), and many callers reconcile
it at once: the 30 s sweep, every API Get and List, each worker's broker sync, Evict, log
followers (spec S24/L12, `spec/quint/lifecycle.qnt`).

- Every writer of a job's record holds `service.lockJob(id)` from reading the record to its last
  write, and reads it under the lock (`reconcile` re-reads the store; never act on a caller's copy
  from `store.list()`). A new writer takes the lock too; a caller already holding it uses
  `reconcileLocked`.
- A job that ended stays ended: Cancel of a terminal job is a no-op.
- A Dispatch error is not proof that nothing was dispatched. A new job is dispatched under its id as
  Nomad's idempotency token (`nomad.TokenDispatcher`); on an error grove stops any copy with that
  token and keeps a `NotDispatched` record that `sweepNotDispatched` re-checks until
  `dispatchCommitWindow` passes. Never return a refusal while a copy may be left running.
- `internal/conformance/lifecycle_test.go` replays each counterexample against the real service and
  `spec/mutants.py` puts each bug back; keep both passing, and change the model with the code.

## `internal/privatejob` — private jobs leave nothing readable

A private job (docs/PRIVATE-JOBS.md) runs a local model on words only its caller may read, in an
offline VM of its own. Everything grove keeps or sends about it is ciphertext under a key that
lives only in memory. Keep it that way:

- The key is never in the payload, dispatch meta, `env_json`, the job record, a log, an API answer
  or a file: only the submit body, `privatejob.Keys` (memory, taken once, expires), the runner's
  memory and the exec channel's stdin. `Keys.Take` zeroes and forgets it.
- `privatejob.Admit` refuses every field grove keeps in the clear and any rerun; it runs only in a
  `network: offline` macOS pool (one job per VM). The Lean `admit` is its transcription: change
  both together (`TestS26_AdmitIsTheLeanAdmit`).
- The runner keeps only lines `privatejob.KeepOutput` accepts. Never relay anything else a private
  job prints, not even "to help debugging"; say only that output was dropped.
- `network: offline` blocks `out @host` and `out 0.0.0.0/0` in Softnet and keeps the job user on
  `lo0` in pf. Never add an exception to either.
- The key and the sealed input wait in `Keys` (`dispatch.submitPrivate`; the record keeps only
  model and ticket, Nomad gets `PrivatePayload` and bookkeeping meta) and leave it once, through the
  operator-only `POST /private/take`, to `grove sandbox run` (`internal/cli/sandbox_private.go`).
  Never give `/private/` another scope (`route_private` in `Auth.lean`).
- The runner (`internal/sandbox/private.go`) puts the run and control directories on a RAM disk it
  mounts for the job, pushes key, input and its own darwin/arm64 grove only inside the bundle on
  stdin, zeroes the key after the push, and passes on only `KeepOutput` lines of stdout (stderr is
  dropped, counted). The guest helper (`privatejob.Guest`, `grove private-guest`) sends the model
  server's output to /dev/null under a Seatbelt profile (writes only to the run dir, loopback only)
  and prints only frames; a failure prints nothing. The only host directory a private guest sees is
  `fleet.PrivateModelsPath`, read-only.
- Each rule is a switch in `spec/lean/Grove/PrivateJob.lean` with a negative control; a new rule
  gets a switch and a control, and the assumptions list in docs/PRIVATE-JOBS.md stays true.

## `internal/cutoff` — the emergency kill switch

`grove cutoff`, `POST /api/v1/emergency/cutoff` (`{"confirm":"CUT OFF"}`, operator or the
`emergency:cutoff` scope, which reaches that route only: `S5b_cutoff_only_cutoff` in
`spec/lean/Grove/Auth.lean`), the panel's Emergency cutoff and Argos all run
`Server.engageCutoff` (`internal/server/handlers_cutoff.go`). It records the cutoff FIRST
(`cutoff.json`, and nothing is revoked if that write fails), then drops join requests and queued
keychain passwords, revokes every node credential (`AccessStore.RevokeForCutoff`: join-issued,
broker, older ones named after a worker; never the operator token or an operator-issued
credential that is no node's) and ends their in-flight requests (`liveRequests`), cancels
pending/running jobs, revokes VM Nomad tokens, drains VM nodes, pauses every worker (operator
reason `emergency-cutoff`) and deletes every VM. Keep it that way:

- A severed worker comes back only through join approval (`restoreAfterCutoff`), which needs
  `grove setup` on the machine. Never add an "undo" or "restore" route, flag or button that skips
  the machine.
- Everything in `grove serve` that acts on workers by itself (fleet reconciler, snooze expirer,
  health monitor) gets `cutoff.Gate`, which hides a severed worker from `ListWorkers` and refuses
  `CreateVM`, `ResumeWorker` and `Exec` (Enrol's channel) for it. A new loop gets the gate too.
- While severed, the worker's resume is refused, its Mac's Tailscale identity is refused
  (`SeveredPeer`), and a revoked credential's 401 names the cutoff and `grove setup`.
- The record holds names, addresses and node ids, never a credential. Orchard worker accounts
  are not deleted (grove's Orchard login can't); the gate is what makes them useless.

`internal/server/handlers_cutoff_test.go` and `internal/cutoff/cutoff_test.go` assert it.

## `internal/snooze` — why a worker is paused

Orchard has one pause bit per worker, so `pauses.json` (next to `devices.json`, mode 0600,
`snooze.Store`) records every reason: snooze, health, operator (`external` for a pause grove
found with no record). The bit is set iff a reason is present. Keep it that way:

- A snooze expiring or `wake` clears only the snooze reason and resumes the worker only when no
  other reason remains (`snooze.Wake`, `Expirer.Tick`); never call `ResumeWorker` otherwise.
- Evicted attempts (`dispatch.AttemptEvicted`) never count as losses: not toward quarantine,
  `MaxAttempts`, or `internal/health`.
- The queue is per pool. A snooze never pins or holds a job to a worker; `dispatch.PoolWaiter`
  only stops a job being failed when no other worker could run it and pushes its pending timeout
  past the snooze. Never add a host constraint to a redispatch.
- `worker:snooze:<name>` is granted to that worker's holder only for `/workers/<name>/snooze|wake`.
- Every writer of a worker's pause state (Engage, Wake, the Expirer, `worker pause|resume`, the
  health monitor) holds `snooze.Store.Lock(worker)` from reading Orchard to its last write, and
  Wake and the Expirer resume *before* clearing the snooze, so a failed resume leaves a lapsed
  snooze to retry, never a pause with no reason (spec S1, L1, L2).
- `PoolHealth.WaitReason` holds a job for a snooze that lapsed but isn't cleared, or that ended
  (`EndedAt`) after the fleet observation was listed (`Plan.ListedAt`): never fail a job as "every
  worker is paused" in that window (spec L4).

## Tailscale SSH proof — keep it that way

`grove worker verify`, `grove setup` and `grove doctor --fix` prove the control plane can `tailscale
ssh <worker account>@<that Mac>` (`install.VerifyTailscaleSSH`, after the Nomad part, whatever that
found): the worker's broker sends `Grove-Worker-Request: ssh=<id>` on its poll (spec S5: no new
route) and `internal/sshprobe` runs `tailscale ssh <account>@<address> -o BatchMode=yes -o
ForwardAgent=no -o ClearAllForwardings=yes true` and answers on later polls (`BrokerEntriesResponse.SSH`).

- Nothing about the command comes from the request. The address is the worker's broker credential
  `Binding.IP` (checked to be a tailnet address), never the request's peer address; the account is the
  worker's reported `GroveReport.Account`, accepted only as `^[a-z_][a-z0-9_.-]{0,31}$` and never
  `root`; the command is always `true`. A worker on the control plane's own machine is `self`.
- Only a bound worker credential gets an answer (not a GPU node, not an unbound one). One run in
  flight and one per minute per worker (15 s after a failed one), an answered id never runs again,
  results live in memory for an hour (`Latest`, the `ssh` line of GET /fleet's worker entries).
- A Tailscale "check" link is never logged, stored, returned or shown: output is classified, not
  relayed (`Classify`: policy, no-account, off, check = works after a person approves, failed with
  the first printable ASCII line, 200 bytes, links stripped). The action text is worked out from the
  status (`FixFor`), by the worker too, never taken from the control plane's words. Never edit the
  tailnet's policy.
- A failure exits non-zero but never hides the Nomad/test-job results and never triggers
  `RepairNomadJoin`. A Mac on Tailscale's macOS app fails without asking (`tailscaleSSHAppFix`); a
  control plane that never answers (older grove) only warns after 45 s. `checkTailscaleSSH` (worker
  Macs only) fails for an app build or SSH off, and warns for no CLI or unreadable prefs; the control
  plane's `workers-ssh` doctor row summarises the latest result per online worker ("not checked yet"
  when none).
- `internal/sshprobe/prober_test.go`, `internal/server/handlers_broker_ssh_test.go`,
  `internal/install/tailscalesshverify_test.go` and `internal/install/workersssh_test.go` assert it.

## Nomad probes — keep it that way

`grove worker verify`, `grove setup` and `grove doctor --fix` prove each of this Mac's VMs runs a
job: the worker's broker sends `Grove-Worker-Request: probe=<id>` on its poll (spec S5: no new
route), and `internal/nomadprobe` runs a test job on each VM and answers on later polls
(`BrokerEntriesResponse.Probe`; the id is the whole request).

- The job is `nomad/jobs/probe.nomad.hcl`, a control-plane-owned fixed script: `echo grove-probe-ok`
  in the pool's runner image (Linux) or `/bin/echo` / `xcodebuild -version` as `_grovejob` on
  `raw_exec` (macOS, the shell job's own user; never a new privilege path). No payload, no meta, no
  env, no caller-chosen image, command, node or pool. `Render` validates every input (node UUID,
  pool, node pool, VM name, runner image).
- One node constraint (`${node.unique.id}`) and the pool's node pool, chosen by the control plane
  from Orchard's running VMs of the requesting worker (the bound broker credential's name, never
  the request), its ready, eligible node of the VM's name. Sealed, GPU and `NoBroker` pools are
  skipped; another worker's VMs are never listed.
- Never through `dispatch.Service`: no `jobs.json` record, no redispatch, no history. The probe job
  is purged (`StopJob(purge=true)`) in a `defer`, whatever happened, and results live in memory for
  an hour (an answered id is never rerun).
- Rate limits: one run in flight and one per 10 minutes per worker (30 s after a run that found a
  failure, so a repair can be followed by a second run); a refused id stays refused. Detail text is
  printable ASCII, 200 bytes.
- Only a bound worker credential (not a GPU node, not an unbound one) gets `Probe`. Keep it that
  way: `internal/server/handlers_broker_probe_test.go`, `internal/nomadprobe/prober_test.go` and
  `nomad/jobs/probe_test.go` assert it.

## Job environments — keep it that way

A shared-pool job's image is its pool's runner image or a digest-pinned image its pool allows,
chosen by the control plane; the clone token runs only in the runner image or the root source task
(spec S11). A native toolchain is likewise chosen by the control plane (spec S22).

- `dispatch.Service.Submit` (`taskImage`) is the only place a build's `task_image` meta is set:
  the environment image after `ValidateEnvironmentImage` (digest, no tag, explicit registry, in the
  pool's `environments.allow`), else the pool's runner image. Never copy a caller's `Meta`, `Env`
  or any other field into it, and never forward `Meta["image"]` (the old passthrough was a bug).
- build.nomad.hcl's `source` task stays on `{{.RunnerImage}}`: it holds the clone token. Only `main`
  uses `${NOMAD_META_task_image}`, and a missing value must fail the task, not default to an image.
- No job falls back to a pool of another OS (`fleet.Spec.FallbackFor`, and `fallbackTarget`
  refuses a `PoolConfig.OS` mismatch): a Linux job waits for a Linux VM, an elastic pool at zero
  scales up for it, and it fails saying why when none can come. Never reintroduce a Linux-to-macOS
  fallback. A toolchain job runs on macOS only when submitted to that pool. Submit is the only place
  `toolchain_json` is set, from the validated, re-marshalled spec (`ValidateToolchain`,
  `canonical`), never from a caller's bytes or `Meta`; the installer runs as `_grovetool` from
  root-owned code and `_grovejob` can't write the cache. Sealed pools refuse environments, and
  `fleet.Load` refuses `environments` on macOS and `toolchains` anywhere but a shared macOS pool.
- `internal/dispatch/environment_test.go`, `internal/dispatch/toolchain_test.go` and
  `nomad/jobs/nomadjobs_test.go` assert it;
  `TestTaskImageInterpolationRealNomad` (real Nomad + docker, `GROVE_NOMAD_BIN`) proves the
  interpolation.

## Native toolchains on macOS — keep it that way

A job's environment may name a rust/node/python toolchain; a shared macOS VM installs it with its
pinned mise (`internal/fleet/toolchain.go`, `nomad/jobs/build.nomad.hcl`).

- The install runs only in the `source` task, as `_grovetool` (never root, never the job user), from
  `/`, after the clone token's file and variables are gone, through the root-owned
  `/usr/local/libexec/grove-toolchain`. The installer re-validates the spec and recomputes its hash;
  the only `mise.toml` mise reads is the one it writes. Nothing a job controls reaches mise's config.
- The result is read-only to the job: `run.sh` prepends a toolchain path to `PATH` only if it lies
  inside the entry's directory. `_grovetool` stays in the pf fence and the SSH block.
- `internal/fleet/toolchain_test.go` and `nomad/jobs/toolchain_test.go` assert it.

## Disk space — keep it that way

Nothing grove leaves on a host may grow without bound (docs/OPERATIONS.md "Disk space"). The disk
guard (`internal/install/diskguard.go`, run by `grove serve` and every broker) caps launchd logs in
place, keeps the newest two self-update `.bak` binaries and prunes Tart's cache (never a VM) through
the Grove Tart shim; `dispatch` drops old finished jobs from jobs.json (`history.go`); the artifact
store keeps 5 GiB free (`artifacts.ErrLowDisk`). A new file grove writes again and again needs a
bound like these, touching only regular files this user owns, never through a symlink.

A worker's VMs live in `~/.tart` or the folder `grove worker storage` recorded (`worker.vmStorage`,
`internal/install/vmstorage.go`). Only the Grove Tart shim carries it (`TART_HOME`). A missing or
unwritable folder stops the worker (exit 78); never create it, and never fall back to `~/.tart`. The
folder changes only while no VM runs.

The control plane's own Nomad client is the exception to Nomad's 80% rule: over it, Nomad deletes a
finished job's log at once, and with it a private job's sealed answer. It keeps its newest 50
allocations whatever the disk use (`nomadSandboxClientGC`; `HealNomadSandboxClient` moves an older
install, only while no sealed or private job runs), and a deleted log is `dispatch.ErrLogsGone` (410),
never an empty one (`spec/quint/joblogs.qnt`).

## The signer — keep it that way

`internal/signer` (docs/SIGNER.md, spec G1 to G5) is the only process that sees the App Store Connect
key. It runs as `_grovesigner` from a root-owned copy of grove (`internal/install/signer.go`).

- It imports no other grove package, and takes a job id, never a file, script or commit from a caller:
  it reads the job from grove's API and asks GitHub about the commit itself. A new `JobRequest` field
  that can change what a build produces must be refused in `checkJob`.
- The key has no way out: no route, log, argument or environment variable. At rest it is sealed by the
  Secure Enclave (`seal.swift`, compiled at setup); never add a plain or password-protected copy.
- The list of apps is root's, and only an admin's yes in `grove doctor --fix` changes it. The signer
  never updates itself, and its user is never one of its clients.
- It uploads to TestFlight and nothing else. Never add a route that releases an app.

## Local socket (`server.socket`)

`internal/localsock` lets a client on the control-plane Mac (Argos) reach the API
without the network. The gate is the peer uid the kernel reports (`peerUID`, per OS), never the
socket's file mode, and `withAuth` still demands a bearer token on it, never Tailscale identity.
Keep both: the token is what stops a later move of the client off this Mac from running with no
auth.

## Building / testing

```
go build ./...
go vet ./...
go test ./...
make build        # binary to bin/grove, version via -ldflags
make test         # go vet + go test
make ui           # cd ui && npm ci && npm run build (only needed once ui/ has content)
spec/check.sh     # every model check, proof and query; needs quint, TLA2TOOLS_JAR, java, lake, go (CODEQL optional); writes reports/junit.xml
lake env formal/specify gate --base origin/main --no-cache   # Specify's gate over openspec/specs, .ael and that report (needs ael)
```

A change to snooze, dispatch reconcile, attempts, fleet TTL/health, Enrol/RollCall, route scopes,
artifact paths or the broker's header swap must keep `spec/check.sh` passing; update the model
when the design changes, and keep each "before" instance failing.
`TestSnoozeConformsToModel` replays sampled `snoozeMBT` traces against the real snooze, server and
health code, and `spec/mutants.py` requires each listed old bug to be caught: when you change that
code, change the model with it, and when you fix a bug a model found, add its mutant.

CI (`.github/workflows/ci.yml`) runs `go build/vet/test` on `ubuntu-latest` and `macos-latest`,
plus the `ui` build when `ui/package.json` exists. Releases (`.github/workflows/release.yml`) run
via goreleaser (`.goreleaser.yaml`) and need no hands: when CI is green on main and the commit
changes what a release ships, `.github/workflows/autorelease.yml` tags the next patch version
(`.github/scripts/next-release-tag.sh`) and calls release.yml for it. release.yml's `gate` job
refuses a tag that is not `vX.Y.Z` or whose commit is not on `main`, and only the `goreleaser` job
holds write permissions: the UI is built (`npm ci --ignore-scripts`) in a read-only job and handed
over as an artifact. Keep both: no npm, and no step that runs repository-chosen code beyond `go
build`, in the job that can publish. A release whose provenance
attestation failed (Sigstore's log answering 500; release.yml tries three times) is one no machine
installs, so the next green main cuts the following patch version from the same code
(`lacks_provenance` in next-release-tag.sh; an unknown answer never releases). Never ask the operator to
push a tag for a patch release; a hand-pushed `v*` tag is only for a new minor or major version.
goreleaser also regenerates `Formula/grove.rb`, on
the branch `formula-update` of this same repo, which reaches `main` by pull request — grove is its own
Homebrew tap, no separate `gm2211/homebrew-tap` repo or PAT.

`main` takes only pull requests that passed `argos/validate`: Argos runs `scripts/check.sh` on its own
Mac for each one. Run it before pushing. GitHub's CI is extra, not what a merge waits for.

**Every pull request: name the files you touch.** Specify's gate (the `formal` job) closes on a
changed or new production file that no requirement in `openspec/specs/` names, and a pull request
that leaves one turns the gate red on `main` for everyone after it. So before pushing a change to
code, images, job files or scripts:

1. `./formal/specify impact --base origin/main` lists the requirements your change touches and the
   changed files nothing names.
2. For each unnamed file, add `- Implementation: <path>` under the requirement it serves, or write a
   new requirement for it in the matching `openspec/specs/<area>/spec.md`: one SHALL sentence, a
   `Formal:` link (or `Formal: none (<reason>)`), at least one `Verify: test <name>` that passes and
   really exercises that file, and a scenario. If the test's package is not in `spec/check.sh`'s
   report list, add it there.
3. `./formal/specify lock`, then `./formal/specify baseline --refresh` (it may only shrink), and
   commit both files with the change.
4. `spec/check.sh`, then `lake env formal/specify gate --base origin/main --no-cache`: the gate must
   say open.

Never bind a file to a requirement it does not serve, never name a test that does not exercise it,
and never delete or re-create `formal/specify.baseline.json` to get past the gate: that needs the
operator's yes. Which files count is Specify's call, not a list here: the gate's "new or changed
unbound source" lines name them (tests and Markdown do not count).

`scripts/release.sh` releases `main`'s tip without waiting for GitHub's CI: it runs `scripts/check.sh` on
that commit and pushes the next patch tag, which starts release.yml. The build and its signature stay on
GitHub; never build or sign a release anywhere else, since no machine would install it.

## If asked to install grove on this machine

Decision tree:

1. **Is this a fresh machine with no `grove` binary?** Run `scripts/install.sh`'s one-liner (or,
   on macOS, `brew tap gm2211/grove https://github.com/gm2211/grove && brew install
   gm2211/grove/grove`) first. Already installed? `brew upgrade grove`.
2. **What role?**
   - Runs jobs (a Mac, ideally always-on, lid open or docked) → `worker`.
   - The one always-on box (Linux, or a dedicated Mac) that should host the control plane →
     `control-plane`.
   - Just wants to submit/watch jobs from here → `client`.
3. **Preview first**: `grove install --role <role> [flags] --dry-run` and read the plan before
   applying it.
4. **Apply**: drop `--dry-run`. Run it as the ordinary account the worker should run as (never
   root; `su - <user>` works, no GUI session needed), or, from an admin account, `grove setup --user
   <user>` (one sudo prompt; the admin's grove renders the root script itself and never runs
   anything the worker user's process produced — `internal/cli/setup_user.go`). The worker role's root steps (`pmset`, the `worker-daemons`
   install of the Orchard worker and broker LaunchDaemons, the `host-firewall` step) run as one
   script through one `sudo` when the user is an admin on a terminal and says yes; otherwise grove
   prints one block for an admin to paste, and you re-run the same command.
5. **Verify**: `grove doctor`.
6. **Remove** (later): `grove uninstall --role worker [--user <user>] --dry-run`, then without
   `--dry-run` (docs/OPERATIONS.md "Removing a worker Mac").

Full walkthrough, flags, and failure modes (Local Network permission popup, FileVault and
reboots, Mac App Store Tailscale, the 2-macOS-VM cap): **[docs/INSTALL.md](docs/INSTALL.md)**.
Day-2 operations (recycling, image rollouts, pausing a Mac, logs, upgrading):
**[docs/OPERATIONS.md](docs/OPERATIONS.md)**.


<!-- specify:begin:formal-workflow -->
## Formal properties (Specify)

Use `./formal/specify capabilities` and `./formal/specify guide` for current commands and examples.
Run `./formal/specify discover` to inventory existing evidence and `./formal/specify status` to choose one gap.
For “assess this repo using specify”, complete adoption unless the user requests a read-only
review. The `assess` command itself stays read-only. Verify the latest official release archive
against SHA256SUMS, compare capabilities and use that release to preview `upgrade --dry-run`,
review and apply `upgrade`, or run `init` for a new project. Preserve customizations. Adopt
applicable features including CI, hooks and PR previews. Check the installed version and run
`doctor`, the full gate below and report any exclusions with reasons. To bring the project to the
current guidance in one step, run the release's `converge` and repeat until it exits 0. It applies
upgrades and configuration defaults and lists each remaining item with an id and a next command.
Use `converge --verify` to move the gate policy toward strict and `--tighten` once it runs clean.

Install verification tools during onboarding, not later. `init`, `upgrade` and `doctor` list each
required tool under `toolchain`. Run `bash formal/install-tools.sh` to install pinned,
checksum-verified tools into `.specify/tools`, which the CLI puts on PATH. Do not use a package
manager such as brew. If a local install is blocked, keep the requirement, the architecture policy
and the gate policy unchanged. Never make a check optional or add a waiver because a tool is
missing locally. Make sure CI installs the tools (`init --ci` or `upgrade --ci`), and report the
blocked command.

Every production language needs a linter that CI and a hook run. `./formal/specify assess` and
`./formal/specify discover` list each language whose linter is missing or never run, with a setup step.
Set it up and read the linter's output before finishing. Specify does not run linters or read their
output.

Beyond common rules, encode project properties as static checks where the property is structural,
such as "handlers never call the database directly", "only the clock module reads system time" or
"library code never panics". Prefer an AST-based rule over grep: the language's linter
configuration first (Clippy `disallowed-methods`, ESLint `no-restricted-syntax`, Ruff `banned-api`),
then a custom rule (Dylint, a go/analysis analyzer for golangci-lint, an ESLint plugin) or
ast-grep and Semgrep for any language. `./formal/specify assess` lists the mechanism per language under
Project rules. Name the requirement in the rule's message, add a fixture that must fail and one that
must pass, and run the rules with the linter in CI and a hook. Keep the requirement's tests and
formal links: Specify does not read lint results. Record the rule, or `none` with a reason when a
linter is not a good fit, as `staticRule` on each new or changed row of the change review. Generate import boundaries from `.ael` with
`./formal/specify boundaries` rather than writing them by hand. Leave behavior that depends on values or
state to tests and models.

Review architecture separately with `./formal/specify assess`. Model boundaries in `.ael/`, bind
production sources, declare forbidden dependencies and add a negative control in `.ael/control.json`.
Check AEL in CI. For unsupported languages record a reviewed waiver with a reason.

When asked to use, install or upgrade Specify, run `./formal/specify assess` and pursue one important
gap in specification coverage or verification within scope. Check undocumented invariants and
paths that bypass verified functions. Compare available authorized read-only logs, metrics, traces
and incidents against current specs. Run `./formal/specify assess --observations events.jsonl` on
sanitized caller events. With no spec, omit requirement IDs and propose candidates. For linked
events add `--rules rules.json` with reviewed rules. Report intended, inferred, observed and
verified behavior separately, including sample size, freshness, blind spots and what improved.
Cite the caller, observation filename and applicable requirement ID. Label hypotheses explicitly.
If telemetry is missing, propose a query or measurement.

Run `./formal/specify investigate --deep` to examine a suspected bug. Confirm intent, reproduce the
counterexample through a production caller and keep a passing control. Preview
`./formal/specify capture --input finding.json` before writing a proposal. Review changed paths with
`./formal/specify drift`.

After committing, run `./formal/specify pr-spec --base origin/main --format markdown` with the fetched
PR target. Include the marked preview in the PR description even without CI. After pushes, pass
`--body current.md` with the latest description and use the output to update it. Preserve other
text and review the result before publishing.

For an offline HTML walkthrough, run `./formal/specify investigate --walkthrough --deep`.
Trace one user action through requirements, callers and counterexamples. Cite sources, distinguish
declared checks from results and flag evidence gaps.

Use `./formal/specify guide --workflow design` to review contrasting examples, decisions and open questions.
Save Markdown drafts with `./formal/specify design --area <area> --change <name> --save`. Propose them
for review before accepting an agreed revision with its decision source.

Run `./formal/specify start "task description"` before editing. Reconcile each affected behavior with
`./formal/specify review --base origin/main` using the fetched target. Generate a draft with `--template`
and complete the review record (in the reviewRecords folder, else formal/review.json) with specific reasons and passing test selectors. Investigate new
symbols even in linked files. Treat unresolved rows as open work. Never edit intent to clear review.

Review inferred properties with the owner. Update OpenSpec requirements before changing behavior.
Use `./formal/specify impact --base origin/main` with the project's target branch to find affected
requirements. Link production callers with `Implementation:`, native harnesses with `Test-source:`,
imported contracts with `Dependency:` and tests with `Verify: test`. Attach checked `Evidence:`
for `conform`, `refine` or `mutate`. Include a matching OpenSpec delta in the same diff when
changing intent, selectors, bounds or bindings. A passing `Verify: test` covers a requirement
under strict. Mark a requirement `Invariant: yes` when it must also have a `Formal:` model. Add
`Formal: none (reason)` only to an invariant or a requirement with no test. Delete waivers that
`converge` lists as redundant. Never introduce a verification exemption to silence a finding.
For positive Quint properties include a negative case with `expect=fails`.
Distinguish observed results from hypothetical counterexamples. Run native tests to refresh reports.
Regenerate configured receipts with `./formal/specify receipt` after fresh runs.

Before pushing or finishing, run `./formal/specify gate --base <ref> --no-cache` locally with the
target branch or commit. Quick hooks skip test reports. Do not assume CI will run.
Review link changes before refreshing the lock.
Report proof scope, model checks, implementation tests and remaining gaps separately.
Use `./formal/specify doctor` to check installation drift.
<!-- specify:end:formal-workflow -->

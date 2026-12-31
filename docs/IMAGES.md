# grove — VM images

grove's fleet is built from two Tart VM templates (`images/macos-worker`, `images/linux-worker`) plus
one plain container image (`images/runner`, the default image for linux jobs). This doc covers
building and pushing them, why they're shaped the way they are, and the contract between an image
and the fleet reconciler / startup-shutdown scripts (`internal/fleet`).

> **macOS profiles:** the default worker uses minimal vanilla-derived Tahoe with Command Line Tools and no full Xcode.
> Apple app builds must explicitly select `xcode.pkrvars.hcl` or configure host Xcode sharing below. The profiles use separate local VM
> names so building one does not replace the other.
>
> **Disk capacity is not disk usage.** The lean profile allows 60 GB; Xcode allows 150 GB.
> Upstream base images currently declare 50 GB and 140 GB respectively. Tart cannot shrink a
> base disk: custom bases may require a larger `disk_size_gb`. Lowering this number does not
> remove installed files or shrink an existing VM.

## Prerequisites (build machine — must be a Mac)

Tart only runs on Apple Silicon Macs (it's built on `Virtualization.framework`), so both worker
images can only be built locally on a Mac, never in GitHub-hosted CI. See `.github/workflows/images.yml`
for what *is* automated (the `images/runner` container) and the `make images` target below for the
manual path. The native Nomad build uses Go 1.27.3, which any newer Go fetches by itself, and
needs an Xcode-selected build host; the tested host used Xcode 27.0. These build tools are not copied into the worker.

```console
$ brew install openai/tools/tart
$ brew tap hashicorp/tap && brew install hashicorp/tap/packer   # or `brew install packer` if your
                                                                  # Homebrew allows the hashicorp tap
$ make images-macos
$ cd images/linux-worker && packer init . && packer validate . && packer build .
```

`make images` builds lean macOS and Linux workers. `make images-macos` builds only lean macOS.
`make images-validate` checks all macOS profiles without pulling or starting a VM. It first builds (or verifies a cached copy of) the pinned native Nomad artifact on the build host.

For iOS/macOS app builds that need full Xcode and Apple SDKs:

```console
$ make images-macos-xcode
# Equivalent, from images/macos-worker:
$ packer build -var-file=xcode.pkrvars.hcl .
```

This creates `grove-macos-xcode-worker`; the default creates `grove-macos-worker`.

## Optional host Xcode sharing

A `macos` pool can share each Mac's own Xcode app read-only with that Mac's VMs instead of storing
a separate copy inside every guest. This is opt-in; omit `hostXcode` to retain the existing
behavior.

Each Mac shares whatever Xcode it has. Macs may differ (a different build, or none at all): a Mac
with no Xcode still runs the pool's ordinary macOS VMs, with only the Command Line Tools, and a job
that needs Xcode asks for it and lands only on a VM that has it (see below). No Mac has to match
another.

The default and host-sharing profiles use the same minimal Tahoe base and provisioning; only the local output name differs. Publish one `lean-<git-sha>` image and reuse it for both ordinary CLT workers and host-sharing workers; there is no need to build or download two image variants. Sharing needs **both** an Xcode-free image and `hostXcode` in the pool. Enabling `hostXcode` does not strip Xcode from an already bundled image or change the pool image automatically. Build a lean guest with a compatible macOS version:

```console
$ make images-macos-host-xcode
# Produces grove-macos-host-xcode-worker from vanilla Tahoe, without full Xcode.
$ tart push grove-macos-host-xcode-worker ghcr.io/gm2211/grove-macos-worker:lean-<git-sha>
```

Add this to the existing `macos` pool, retaining its other settings:

```yaml
name: macos
image: ghcr.io/gm2211/grove-macos-worker:lean-<git-sha>
hostXcode: {}
```

`hostXcode` takes three optional fields:

- `path`: the app to share. Only `/Applications/Xcode.app` is accepted, which is also the default:
  it is the app a Mac advertises (next section), so sharing another would run guests on a build the
  Mac never reported. An older `fleet.yaml` that names another app must drop `path` (or move the
  app to `/Applications/Xcode.app`).
- `buildVersion`: when set, only Macs whose Xcode is exactly this `ProductBuildVersion` share it;
  the other Macs run the pool's VMs without Xcode. Unset, every Mac shares the one it has. Find a
  Mac's build with `plutil -extract ProductBuildVersion raw /Applications/Xcode.app/Contents/version.plist`.
- `components`: Xcode components Apple ships outside `Xcode.app`, which sharing the app therefore
  does not bring, e.g. `components: [MetalToolchain]` (without it `xcodebuild` fails a Metal
  shader build with "cannot execute tool 'metal' due to missing Metal Toolchain"). A shared VM
  that mounts Xcode downloads each one it lacks as it starts, with `xcodebuild -downloadComponent`
  through its worker's broker proxy (about 840 MB and half a minute for the Metal Toolchain), and
  keeps it until the VM is rebuilt. Best effort: a download that fails is logged in the guest and
  the VM still takes jobs. Names are letters and digits only, at most eight. Sealed VMs have no
  broker and get none.

- `platforms`: simulator runtimes to install, any of `iOS`, `watchOS`, `tvOS`, `visionOS`, e.g.
  `platforms: [iOS]`. Simulator runtimes are guest-local disk images, so a shared Xcode brings
  none, and installing one needs root, which a job user never has. A VM that mounts Xcode runs
  `xcodebuild -downloadPlatform <name>` as root through its worker's broker proxy before Nomad
  starts, so the first Xcode job already has the runtime. It is several GB per VM (about 8 GB for
  iOS) and adds minutes to the VM's first boot: check the VM's disk first. Best effort, like
  `components`. Sealed VMs get none.

### How a Mac says it has Xcode

The worker wrapper (`run-orchard-worker.zsh`) reads
`/Applications/Xcode.app/Contents/version.plist` each time the worker starts and adds the Orchard
worker label `xcode=<ProductBuildVersion>`; with no readable build it adds none. So after an Xcode
update, restart the worker to report the new build. The label is computed, never stored:
`grove install` keeps only the labels you configured (`--labels`) in the worker's identity record.

Placement is not affected: the pool's `workerSelector` still decides which Macs run its VMs, and an
Xcode label neither adds nor removes a Mac. For each VM, grove mounts the Mac's Xcode only when
that Mac carries a well-formed `xcode` label (and, if `buildVersion` is set, it equals it). A Mac
whose Xcode changes (or appears, or goes away) is the only one whose VM is rebuilt by the normal
drift check, because the VM's mount and startup script changed. Others are not touched.

### What a VM tells Nomad, and how a job asks for Xcode

Every VM of the `macos` pool writes two client meta keys: `xcode = "true"` or `"false"`, and
`xcode_build = "<build>"` (empty without Xcode). A job asks for Xcode with `"xcode": true` in the
`JobRequest` (`grove dispatch --xcode`, the MCP `grove_run` `xcode` argument); grove then
dispatches it to the Xcode variant of the pool's job, `grove-<kind>-macos-xcode`, which constrains
on `${meta.xcode} = "true"`. The variants exist only for a shared macOS pool with `hostXcode`;
`xcode` on a Linux, sealed or `hostXcode`-less pool is refused with a 400. An Xcode job stays in its pool (no
fallback) and waits if no VM with Xcode is up. Asking for a particular build is not supported: use
`buildVersion` to keep a pool's Xcode VMs on one build, and read `xcode_build` from the job's node if it
matters.

Upgrade note: every macOS VM now writes `xcode` meta, so the first reconcile after upgrading grove
rebuilds the pool's VMs once (the drift check notices the new startup script).

### Controller flag and policy

Orchard disables host sharing by default. An administrator must explicitly add
`--insecure-allow-host-dirs` to the controller's `controller run` service arguments and restart
that controller (`grove install` adds it when a pool has `hostXcode`). Configure a narrow
read-only allowlist through the existing authenticated Orchard CLI:

```console
$ orchard get cluster-settings
$ orchard set cluster-settings --host-dir-policies=/Applications/Xcode.app:ro
```

The `set` command appends a policy. Policies are alternatives: a broader writable policy such as
`/Applications` still permits writable requests even after adding this narrower read-only policy.
Ensure no existing writable policy covers the app before enabling host sharing.
Grove always requests only this app as read-only, under the fixed share name `grove-xcode.app`.
No worker-side flag is required. A Mac's Xcode app must remain installed and unchanged while its
VMs use it; replacing or updating it changes the label at the next worker restart, and that Mac's
VMs are then rebuilt.

The guest selects `/Volumes/My Shared Files/grove-xcode.app/Contents/Developer`. Startup checks
the mounted build against the one its Mac reported (and `buildVersion` when set) and Xcode's
minimum macOS version, then performs guest first-launch setup before starting Nomad. It also
raises `kern.maxvnodes`: a guest that runs out of vnodes sees shared files under new file IDs, and
app builds then fail at random with `redefinition of module 'SwiftShims'`. Missing
shares, changed builds, incompatible guest OS versions, or failed Xcode setup stop startup. For
example, an Xcode build requiring macOS 26.6 cannot run in the Sequoia guest. Override the base
image if the Tahoe profile does not meet your selected Xcode's minimum version.

Only the Xcode app is shared. DerivedData, package caches, simulator runtimes, signing identities,
and job outputs remain guest-local and can still consume disk. Host Keychain and developer home
are not shared. This saves the app's duplicated storage; it does not remove the guest OS or its
build data. Use the full-Xcode image when workers need an independent toolchain lifecycle.

## Pushing to GHCR

Packer's `tart-cli` builder produces a local VM (`~/.tart/vms/<vm_name>`); pushing it is a
separate, manual `tart` command — the plugin has no push post-processor:

```console
$ tart login ghcr.io -u <github-username>          # prompts for a PAT with write:packages scope
$ tart push grove-macos-worker ghcr.io/gm2211/grove-macos-worker:base-<git-sha>
$ tart push grove-macos-xcode-worker ghcr.io/gm2211/grove-macos-worker:xcode-<git-sha>
$ tart push grove-linux-worker ghcr.io/gm2211/grove-linux-worker:latest
```

Replace `<git-sha>` with the source revision. Push only the profiles you built and validated.
Use immutable profile tags in `fleet.yaml`'s `pools[].image`, then deliberately recycle workers.
Existing macOS fleets using `:latest` may depend on Xcode: do not overwrite that tag with a lean
image as part of this migration. Select an `xcode-<git-sha>` tag for those fleets; use a
`base-<git-sha>` tag only where jobs do not require full Xcode. Both profiles retain the `macos`
pool and Nomad `raw_exec` contract; this change does not add automatic toolchain routing or a
new pool name. Prefer the existing Linux pool for jobs that do not require macOS.

### Nothing from the build Mac may be in an image

A guest built on a Mac gets that Mac's DNS settings over vmnet's DHCP and sees its mDNS name. A
tailnet's search domain (`<name>.ts.net`) reached `/private/var/run/resolv.conf` and the unified
logs (`/private/var/db/diagnostics/*.tracev3`) of a pushed image this way, and the build Mac's
host name reached the logs. For the build, the guest's DHCP search domains are replaced with
`invalid` and its DNS servers with public resolvers (vmnet's DNS proxy forwards to the build Mac's
resolver, which may be an unreachable tailnet one), so the guest doesn't learn the tailnet name;
both are restored to DHCP at the end, so a VM made from the image takes its own worker's vmnet
gateway, the only resolver the worker's pf fence allows. The build's last provisioner removes the resolver file, DHCP
leases, shell histories and the unified logs, and scans the guest with `images/scan/scan-root.sh`.
The scan reads every regular file, binaries included, for tailnet names and Tailscale auth keys,
and the configuration and home directories for GitHub tokens and tailnet addresses. The guest
keeps logging until it powers off (a leaked image's last log file was written 1.5 minutes after
the provisioning shell ended, with the tailnet name in it), so the `make images-macos*` targets
then scrub the stopped VM's Data volume from the host (`images/scan/scrub-tart-vm.sh <vm>`: the
same logs, resolver file, leases and histories; it refuses a VM Tart doesn't report as stopped),
and scan it (`images/scan/scan-tart-vm.sh <vm>`), which adds the build Mac's own names and user
(`GROVE_SCAN_IDENTIFIERS` takes more). Either scan failing means: do not `tart push`. An image built before this check must be
scanned, or rebuilt, before its package is ever made public, and making a package public exposes
every version in it.

### Packages are private by default — workers need access too

`tart push` creates a GHCR **package** the first time it runs, and GitHub Container Registry makes
every new package **private by default**. Unlike a repo's visibility, there is **no GitHub API to
change a package's visibility** — it's a UI-only setting. Every worker that pulls the image (via
`tart` from `internal/fleet`'s reconciler, at VM create time) needs either:

1. **The packages made public** (one-time, per package, simplest for a fleet with several
   workers): on GitHub, go to **Packages -> `grove-macos-worker`** (and `grove-linux-worker`
   separately) **-> Package settings -> Change visibility -> Public**.
2. **Each worker logged in to the registry**: `pbpaste | grove registry login --user
   <github-username>` with a PAT that has only `read:packages` copied (or in
   `$GROVE_REGISTRY_TOKEN`; never an argument) — see docs/INSTALL.md's "Registry access for
   private worker images". This runs `tart login <registry>
   --password-stdin`, caching the credential in the worker's own keychain the same way a manual
   `tart login` would, and records a marker (`~/.config/grove/registry-login.<registry>`, never the
   token) so it's idempotent across re-runs.

If neither is done, the fleet reconciler still *creates* the VM record in Orchard, but the actual
`tart pull`/run on the worker fails with an auth error — the VM sits `pending` or shows an error
status. That surfaces in two places: `grove vm ls`'s STATUS column, and the Orchard worker's own
log (`~/Library/Logs/grove/orchard-worker.err.log` on the worker — see docs/OPERATIONS.md's Log
locations table). `grove doctor`'s `registry-login` check flags this proactively whenever
`fleet.yaml` references a `ghcr.io` image that ghcr.io refuses to serve anonymously (it asks, with
no credential) and the machine `grove doctor` runs on has no login. A public image passes with no
login. On a terminal, doctor then walks you through it: open the package's settings to make it
public, or type a read:packages token (hidden) that it arms on the control plane.

## Base image choice

| Image | Base | Why |
|---|---|---|
| `macos-worker` (default) | `ghcr.io/cirruslabs/macos-tahoe-vanilla` (pinned digest in the template) | Minimal macOS, with only CLT, Homebrew, Tart guest transport and Grove job prerequisites added. No inherited CI runners, Ruby installations, GCC or AWS CLI. Inherited auto-login and passwordless sudo are verified during provisioning. |
| `macos-xcode-worker` (explicit profile) | `ghcr.io/cirruslabs/macos-sequoia-xcode:latest` | Full Xcode for Apple app builds. The profile verifies Xcode and runs license/first-launch setup. |
| `macos-host-xcode-worker` (explicit profile) | `ghcr.io/cirruslabs/macos-tahoe-vanilla` (same pinned digest) | Same lean guest; compatible host Xcode is mounted read-only at startup through `hostXcode`. |
| `linux-worker` | `ghcr.io/cirruslabs/ubuntu` (arm64; 24.04, pinned digest in the template) | Cirrus Labs' maintained arm64 Ubuntu Tart image; matches the arm64 host architecture (Apple Silicon), so no CPU emulation for the guest OS itself — only for the *containers it runs* (see Rosetta below). |
| `runner` | `ubuntu:24.04` (pinned digest in the Dockerfile) | Plain container, not a Tart VM — this is what actually executes `build`/`agent`/`shell` job scripts on the linux pool (see docs/JOBS.md). Built for both `linux/amd64` and `linux/arm64` by CI. |

## Native Nomad dependency and release acceptance

The official Nomad 2.0.7 ARM64 binary panics in Tart guests exposing only one CPU performance
level: the missing efficiency-core count becomes -1. Grove carries a narrow Darwin topology
patch against the exact upstream source revision. `make images-nomad` builds
`2.0.7+grove.1` on the host with pinned source/toolchain inputs and runs the scanner regression
checks. The worker contains only the binary and `/usr/local/share/grove/nomad-build.json`, not
the Go compiler, source or build caches. Do not replace it with an unverified Homebrew upgrade.
Remove the patch once an official ARM64 release passes the same guest tests.

Every Packer profile now boots an isolated local Nomad server/client and requires a completed
`raw_exec` allocation before the image build succeeds. Temporary server state is removed.
Fleet startup also checks local Nomad API readiness, so a crash-looping launchd service is not
reported as a successfully started worker. These checks complement the Grove dispatch matrix;
they do not establish simulator or signing support.

Build and publish a new immutable image tag, canary it, then drain/recycle affected workers.
The image build remains a local Apple Silicon workflow; CI does not automatically publish Tart
VMs. Review OS/tool updates and re-run acceptance before rebuilding. A pinned source checksum
and build manifest are provenance controls, not a vulnerability scan or signed release.

## Native toolchains (mise)

The macOS image bakes one pinned [mise](https://mise.jdx.dev) release at `/usr/local/bin/mise`:
a specific GitHub release asset, downloaded in the Packer template and checked against a pinned
SHA-256 (`mise_version`, `mise_sha256`), not Homebrew's moving formula. It installs the rust, node
and python toolchains a job's environment names (docs/OPERATIONS.md "Native toolchains on macOS");
nothing else is installed system-wide for it. No `rustup` is baked: mise's rust backend uses
rustup and fetches `rustup-init` itself when the `RUSTUP_HOME` it is given has none, and the
installer always gives each toolchain entry its own. Brew's `node` and `python@3.12` stay for the
image's own tooling and are not the job's toolchain. The installer, its user (`_grovetool`) and the
cache directory are not in the image: the fleet startup script creates them on every boot.

To bump mise: pick a release at least 72 hours old, take the macOS arm64 binary's hash from the
release's `SHASUMS256.txt`, change both variables and rebuild. Cache entries are named after the
mise version, so the new version never reuses an old entry.

## Specify and its tools

[Specify](https://github.com/gm2211/specify) and everything its gate runs are installed in the
runner image and in the macOS worker image, on `PATH` for every job:

| Command | What it is |
|---|---|
| `specify` | Specify itself, the latest release when the pins were last moved |
| `quint` | Quint, with its evaluator, Apalache and TLC already in `QUINT_HOME` |
| `lean`, `lake` | Lean |
| `ael` | AEL, the architecture check |
| `lsc`, `dafny` | LemmaScript and the Dafny it runs |
| `verus` | Verus, with a Rust toolchain only it uses |
| `openspec` | OpenSpec |
| `tlc` | TLC on its own (`/opt/grove/formal/tla/current/tla2tools.jar`; `TLA2TOOLS_JAR` in the runner image) |

A project's own `./formal/specify` still runs the version that project pins. The Linux worker VM has
none of this: its jobs run in the runner image. A job that names another environment image has what
that image has.

`images/formal-tools/install.sh` installs them all for Linux (amd64, arm64) and Apple Silicon. The
versions and SHA-256 hashes are in `pins/`, npm's in `npm/package-lock.json`; bytes that don't match
install nothing. `verify.sh` then runs each tool on a small problem, as an unprivileged user, and an
image where one fails is not finished. Lean is most of the size: about 3 GB of the 4.4 GB unpacked.

### Moving to the latest Specify

```console
$ images/formal-tools/update.py      # rewrites the pins; prints the new version, or nothing
$ # commit, pull request, merge: images.yml builds and pushes the runner image
$ scripts/pin-runner-image.sh        # makes that image grove's default; commit, merge
```

`update.py` takes the tool versions from the Specify release itself (what its gate was checked
with) and refuses an archive whose hash isn't the one Specify names. The second commit changes what a
release ships, so autorelease cuts one, and the fleet follows by itself: Linux jobs run the new
image, and a shared macOS VM, rebuilt for the new startup script, updates its tools at boot, before
it takes a job (`internal/fleet/formaltools.go`; at most ten minutes, and a failure keeps the
image's versions). A new Specify alone is a few megabytes in both cases, because each tool is its
own image layer. A macOS image built before these tools existed gets none at boot: rebuild it once
(`make images-macos`).

## Size expectations

Tart images are full macOS/Linux disk images, not layered containers — expect them to be large
and slow to transfer:

- `grove-macos-worker`: 60 GB virtual capacity. Actual host usage depends on the base revision
  and job data; measure the finished image rather than treating capacity as allocated space.
- `grove-macos-xcode-worker`: 150 GB virtual capacity. Full macOS/Xcode images can occupy tens
  of GiB before any Grove job runs. Keep this profile only on hosts that need Apple builds.
- `grove-linux-worker`: ~8-15 GiB (Ubuntu + Docker + build-essential + Nomad).
- `grove-runner` (container, not a Tart VM): about 5 GB unpacked, most of it Specify's tools (see
  above), layered/cached normally via GHCR.

Use `tart list` and `du -sh ~/.tart/vms/<vm_name>` to inspect local usage. Cached bases and APFS
clones can share blocks, so directory sizes do not necessarily sum to unique physical usage.
After builds, `tart prune --entries caches --older-than 7` removes old downloadable cache entries
without deleting local workers. Live workers still need the fleet's normal drain/recycle flow;
never delete their disk files directly. Template changes affect newly built images only.

## The two-file Nomad client config contract

Both worker images bake in a Nomad client config split across two files, because the parts that
never change (data dir, driver plugins, `node_class`) are baked into the image, while the parts
that are only known at boot (which control-plane to dial, which pool/host this particular VM is)
are written by the fleet's VM **startup script** (see `internal/fleet`, `Pool.StartupScript` in
ARCHITECTURE.md's fleet spec) every time a VM starts:

| | macOS (`images/macos-worker`) | Linux (`images/linux-worker`) |
|---|---|---|
| Nomad config dir | `/usr/local/etc/nomad.d` | `/etc/nomad.d` |
| Static file (baked into image) | `client.hcl` — `data_dir`, `client { enabled = true, node_class = "macos" }`, `raw_exec` plugin enabled | `client.hcl` — `data_dir`, `client { enabled = true, node_class = "linux" }`, `docker` (`volumes.enabled = false`, `allow_privileged = false`, image GC, and an `auth.config` pointing at `/etc/grove/registry/config.json`) + `raw_exec` plugins enabled |
| Dynamic file (overwritten by the startup script every boot) | `grove-meta.hcl` — `client { servers = [...] meta { pool = "macos" host = "<worker>" } cpu_total_compute = <ncpu*2000> }` | same shape, `pool = "linux"`; `cpu_total_compute = <nproc*2000>` on arm64 only |
| Supervisor | `launchd` — `/Library/LaunchDaemons/com.grove.nomad.plist` (`KeepAlive`, runs `nomad agent -config /usr/local/etc/nomad.d`) | `systemd` — `nomad.service` (`Restart=on-failure`, `nomad agent -config /etc/nomad.d`) |

**`cpu_total_compute` (macOS, and arm64 Linux).** On arm64 Linux, Nomad reads CPU MHz from
`/proc/cpuinfo`, which has none there, so a Linux VM on Apple Silicon fingerprints
`cpu.totalcompute=0` and no job fits. The Linux branch writes the same `nproc * 2000` override when
`uname -m` is `aarch64`/`arm64`; x86 Linux keeps Nomad's own fingerprint.

**macOS:** Nomad's stock CPU fingerprinter badly under-reports on Apple
Silicon — a real M5 Max worker fingerprinted `cpu.totalcompute=24` (`cpu.frequency=4`,
`cpu.numcores=18`; it's effectively treating GHz as MHz-per-core instead of deriving a usable
total). Since every job's `resources.cpu` is specified in MHz (see docs/JOBS.md), a node
fingerprinting single-digit MHz fails placement for *any* real job with `DimensionExhausted cpu` —
see docs/OPERATIONS.md's troubleshooting entry. Because `images/macos-worker` is one generic image
run on whatever Mac model a given worker happens to be, this can't be a fixed value baked into the
static `client.hcl` — it's computed per boot instead, in the startup script
(`internal/fleet/scripts.go`'s `nomadMetaScript`, only on the `Darwin` branch) as
`$(sysctl -n hw.ncpu) * 2000` MHz/core, and written into the dynamic `grove-meta.hcl`'s `client {}`
block alongside `meta`. `grove doctor` also checks for this (see docs/OPERATIONS.md) by listing
Nomad nodes and warning when a `macos`-class node's fingerprinted CPU is implausibly low.

**The docker plugin's registry login.** A Linux VM's docker driver pulls the pool's `runnerImage` and
each job's environment image anonymously unless it is given a login, which a private image
(`ghcr.io/gm2211/argos-ci`) needs. `client.hcl`'s `plugin "docker"` block therefore names
`auth { config = "/etc/grove/registry/config.json" }`, a Docker `config.json` the driver reads at
every pull. The startup script creates it empty (`{"auths":{}}`; the driver fails a pull when the
file is missing) and the control plane's enrolment (`Reconciler.Enrol`, over Orchard exec, secret on
stdin) fills it in, root-only, when the VM's pool runs an image the operator-armed credential
covers (`grove registry pull enable`, docs/OPERATIONS.md "Pulling private images").

**Nomad does not merge a second `plugin "docker"` block into the first; it replaces it.** `nomad
agent` merges the files in `-config` in name order, and `PluginConfigSetMerge` merges plugin blocks
*by plugin name*, but `PluginConfig.Merge` then assigns the later block's whole `config` map
(`if len(o.Config) != 0 { m.Config = o.Config }`, read in hashicorp/nomad v1.11.3). A drop-in with
only `auth` would silently turn `volumes.enabled` back on (Nomad's default) and drop
`allow_privileged = false`, which are what stop a job mounting the VM's filesystem. So the
startup script writes `/etc/nomad.d/grove-docker.hcl` with the **complete** block
(`fleet.linuxDockerPluginBlock`, which sorts after `client.hcl` and replaces its block outright)
on every boot. That is how a VM built from an image older than the `auth` block gets the login
with no rebake. `internal/fleet`'s `TestLinuxDockerPluginBlockMatchesTheImagesClientHCL` fails if
`images/linux-worker/files/client.hcl` and `linuxDockerPluginBlock` ever differ. Change both
together.

`nomad agent -config <dir>` merges every `*.hcl` file in the directory, so shipping the static half
in the image and letting the startup script drop in the dynamic half means: (a) the image never
has to know the control-plane's address at build time, and (b) a VM recreated on a different host,
or with a fleet.yaml pointing at a new control-plane address, picks up the right config on its
very next boot with zero image changes — see ARCHITECTURE.md's "Recycling / hygiene" section for
why VMs get recreated in the first place (node drained → Orchard deletes → reconciler recreates
from the image).

The **shutdown script** (also fleet-owned, runs inside the guest before Orchard deletes the VM)
does not wait for jobs. With Nomad ACLs on, the control plane drains the node and does any
waiting; without them the script calls `nomad node drain -self -enable -deadline 2h`. The image
itself needs nothing special for either, only a correctly configured Nomad client.

## Tailscale

The macOS image installs the **standalone** (non–App-Store) Tailscale build; the Linux image
installs none:

- macOS: `brew install tailscale` — the plain formula, which ships `tailscaled` as a LaunchDaemon
  that behaves like the Linux daemon and starts headless before any user logs in. The Homebrew
  *cask* (`tailscale-app`) is the sandboxed Mac-App-Store-equivalent GUI build, which only starts
  once someone is logged into a GUI session — unusable for a worker VM that reboots unattended.
  See ARCHITECTURE.md: "Tailscale standalone variant (not App Store — that one doesn't start
  before login)".
- Linux: nothing. The template used to pipe `tailscale.com/install.sh` into a root shell; since
  no VM joins the tailnet, the daemon was only ever turned off again at boot, so the step is gone.

No VM joins the tailnet: the fleet startup script turns the image's Tailscale daemon off in every
guest, shared or sealed. A shared VM's Nomad client reaches the control plane through its host
Mac's NAT (the host is on the tailnet), at the address the control plane resolved its Nomad host
to. The startup script's "off" step tolerates a guest with no Tailscale at all, so Linux images
built before and after the removal both work. The macOS image still carries Tailscale only because
removing it is a separate image change.

## Rosetta (linux-worker only)

Apple Silicon Macs run **arm64** Linux guests, but plenty of tools (and Docker images) are only
published for `amd64`. `linux-worker.pkr.hcl` sets `rosetta = "rosetta"` on the Tart source, which
shares the host's Rosetta 2 translator into the guest as a virtiofs mount tagged `rosetta` —
*provided* whoever runs the VM also passes `tart run --rosetta rosetta <vm>` (the fleet startup
script does). `images/linux-worker/files/rosetta-binfmt.sh` (run at boot by a `rosetta-binfmt.service`
oneshot unit, before `docker.service`) mounts that share at `/mnt/rosetta` and registers it with
the kernel's `binfmt_misc`, so an `amd64` container's ELF binaries transparently execute through
Rosetta instead of failing or falling back to slow QEMU emulation. This is best-effort: if the VM
wasn't started with `--rosetta rosetta`, the script logs and exits 0 rather than failing the boot.

## Which container a Linux job runs in

A Linux job runs in its pool's `runnerImage` (default: `images/runner` at a pinned digest, see "The
default runner image" below), except a `build` job that
names an `environment`: the control plane puts that digest-pinned, allowlisted image in dispatch
meta `task_image` and the build's `main` task runs it (docs/JOBS.md "Job environments"). Job
environment images are pulled on the VM at job start, so the Linux worker's static `client.hcl`
sets `gc { image_delay = "24h" }` on the docker plugin: Nomad removes a pulled image a day after
its last use, and a long-lived VM's disk doesn't fill with toolchain images. Nothing in an image
gives a job the VM's docker socket.

### The default runner image

A pool with no `runnerImage` runs `dispatch.DefaultRunnerImage`
(`internal/dispatch/nomadjobs.go`): `ghcr.io/gm2211/grove-runner@sha256:…`, a **digest**, not
`:latest`. The runner image is where a build's `source` task holds the private-repo clone token,
so it gets the rule a job's environment image already has: the reference names the content, and a
push to the repository cannot change what runs.

- `.github/workflows/images.yml` builds `images/runner` on every change to it or to
  `images/formal-tools` on `main` and pushes
  `:latest`, `:sha-<short commit>` and `:sha-<full commit>`. Its run summary prints the pushed
  `ghcr.io/gm2211/grove-runner@sha256:…`.
- **A new build is not the default until `DefaultRunnerImage` is changed to that reference** in a
  commit, which `scripts/pin-runner-image.sh` writes (`TestDefaultRunnerImageIsPinnedByDigest` keeps it a digest). Until then every grove
  release keeps running the image it was released with. Don't delete a package version a released
  grove still names.
- To use a build before it is the default, or your own image, set the pool's `runnerImage` in
  fleet.yaml, by digest:

  ```yaml
  pools:
    - name: linux
      runnerImage: ghcr.io/gm2211/grove-runner@sha256:<64 hex digits>
  ```

  `docker buildx imagetools inspect <image>:<tag>` prints a tag's digest (use the index digest, so
  arm64 and amd64 both resolve), as does the registry call under "Rebuilding after a base image
  update". A `runnerImage` that is a tag still works, and `grove serve` logs a warning for it once
  (`fleet spec: pool "linux": runnerImage … is a tag …`), because whoever can push to that
  repository then decides what runs next to the clone token.

## Rebuilding after a base image update

Cirrus Labs updates `macos-sequoia-base`, `macos-sequoia-xcode`, and `ubuntu` periodically.
Update the base reference in the relevant template or Xcode variable file, rebuild, retag, and
push — the fleet reconciler picks up the new image the next time it recreates a VM (on its next
TTL expiry, or immediately for VMs you recycle with `POST /vms/{name}/recycle`).

The macOS and Linux templates and the runner's Dockerfile name their base **by digest**, so a
rebuild uses the image that was looked at, not whatever the tag points at that day. To read a
tag's current digest without pulling it (ghcr.io shown; Docker Hub is the same with
`auth.docker.io/token?service=registry.docker.io&scope=…` and `registry-1.docker.io`):

```
repo=cirruslabs/ubuntu tag=24.04
token=$(curl -fsS "https://ghcr.io/token?service=ghcr.io&scope=repository:$repo:pull" | jq -r .token)
curl -fsSI -H "Authorization: Bearer $token" \
  -H 'Accept: application/vnd.oci.image.index.v1+json, application/vnd.oci.image.manifest.v1+json, application/vnd.docker.distribution.manifest.list.v2+json, application/vnd.docker.distribution.manifest.v2+json' \
  "https://ghcr.io/v2/$repo/manifests/$tag" | grep -i docker-content-digest
```

The runner's Node.js and Go tarballs are checked against the SHA-256 their projects publish
(`images/runner/Dockerfile` says where each comes from); bump version and checksums together.

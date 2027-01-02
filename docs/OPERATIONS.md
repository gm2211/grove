# Operating grove

## Recycling / hygiene

Nothing long-lived is cleaned in place — it's replaced. See ARCHITECTURE.md's "Recycling /
hygiene" section for the full mechanism; the short version:

1. Every worker VM has an Orchard **TTL** (fork feature, e.g. `ttl: 12h` in `fleet.yaml`).
2. 2 hours before it expires (half the TTL, if that is shorter), grove's reconciler replaces the
   VM: at once when it is idle, else it drains its Nomad node and replaces it once the job is done.
   The TTL is the backstop: at expiry Orchard deletes a VM still there, running its
   **ShutdownScript** (fork feature) inside the guest first. The script does not wait for jobs: one
   still running at the TTL is cut off (and run again if it may be). This takes Nomad mutual TLS and
   a token; without them grove only drains the node a couple of minutes before the TTL. With Nomad ACLs on, the VM's
   own token is read-only, so it can't drain itself (or any other node); without ACLs the script
   runs `nomad node drain -self` itself. Orchard never learns Nomad exists.
3. grove's fleet reconciler notices the VM is gone (or spec drifted) and recreates it from the
   pool's `image`.

To force a recycle right now (bad VM, want fresh image): `POST /api/v1/vms/{name}/recycle` (drains
via Nomad, then deletes; the reconciler recreates it). `orchard delete <name>` directly skips that
drain; the roll call (below) then drains the node within a tick, since its VM is gone.

## Nomad ACLs and node tokens

`grove install --role control-plane` runs Nomad with ACLs on. It bootstraps them once and keeps
the management token in `config.yaml` (`nomad.token`, file mode 0600); `grove serve` and the CLI
send it on every Nomad call. A request without a token (from the tailnet, or from inside a job)
gets nothing. An install made while ACLs were off is migrated by re-running the installer: it
re-renders `server.hcl`, restarts Nomad once, and bootstraps. If Nomad was already bootstrapped by
hand, set the existing management token with `grove config set nomad.token -` (paste the token on stdin).

Secrets stay off the screen and off argv. `grove config show` prints every secret field
(`nomad.token`, `orchard.token`, `server.token`, `enrollment.issuerToken` and the retired
`tailscale.authKey` / `artifacts.accessKey` / `artifacts.secretKey`) as `<set, len N>`, never the
value. Grove moves inline tokens on the first load into the owner's 0700 `credentials` directory
beside the configuration, in separate 0600 files named `server`, `orchard`, `nomad` and `issuer`.
It writes the files before removing the values from YAML. Conflicting values or unsafe files stop
the migration. Doctor reports the names it migrated. `grove config set <secret-key> -`
reads the value from stdin, and a secret given as an argument prints a warning. The files that
hold secrets (`config.yaml`, `secrets.json`, `devices.json`, `github.json`) are refused when they
are a symlink, not a regular file or owned by another user, and are tightened to mode 0600 when
they are not; `grove doctor`-style fixes are `rm` the link and put the real file in place.
`grove install --token` still works but warns; use `--token-file -` (stdin), `--token-file <path>`
or `$GROVE_TOKEN`.

With `nomad.token` set, the fleet reconciler also gives each VM it creates:

- **its own node token** (Nomad policy `grove-node-read`: `node` and `agent` read, nothing
  writable, no namespace access, named `grove-vm/<vm>`). It sits only in the VM's shutdown script
  environment, never on the VM's disk, so jobs never see it. Draining is the control plane's job: grove drains a VM's node before it deletes
  the VM and before its TTL, so a VM can't drain, mark ineligible or purge any node, its own
  included. Tokens minted under the old `grove-node` policy (node write) keep working until their
  VMs are recycled; the upgrade recreates them all. The reconciler revokes a VM's token once
  Orchard has removed the VM (`nomad acl token list` shows the live ones).
- **ACL enforcement in the VM's own Nomad client**, so a job can't read other allocations' files
  or logs through `127.0.0.1:4646`.

VMs created before this keep running unchanged and pick both up on their next recycle. To apply
it now, recycle them with `POST /api/v1/vms/{name}/recycle`, which drains through grove's own token
first (their old shutdown script has no token, so its own drain step fails).

## Nomad mutual TLS and client introduction

ACLs gate Nomad's API, not who may register as a client node. Without more, anything that reached
the server's RPC port (4647) — any tailnet device, or a job inside a VM, through the host's NAT —
could start `nomad agent -client` with `meta { pool = "linux" }` and be handed real jobs, with
their payloads. So `grove install --role control-plane` also:

- **creates grove's own CA** in `~/.config/grove/nomad/tls/` (`internal/pki`; keys mode 0600, the
  CA key never leaves the control plane) and certificates for the server (`server.global.nomad`
  plus the address it binds), for grove itself (`cli.pem`, which `nomad.clientCert` points at),
  and for the control plane's own sandbox-host client (`node.pem`, `client.global.nomad`). VMs
  never get that one: each gets a certificate of its own at enrolment (below);
- **turns on mutual TLS** for Nomad's RPC and HTTP, with `verify_server_hostname` (a client
  certificate cannot pose as a server) and `verify_https_client` (the HTTP API answers only
  CA-signed callers, on top of the ACL token). `nomad.url` becomes `https://`;
- **enforces client introduction strictly**: a node registers only with an introduction token
  bound to its node name and node pool, minted by grove. Once registered, a node authenticates
  with the identity the server issued it, so a reboot rejoins without a new token;
- **runs the control plane's sandbox-host client as its own agent** (`com.grove.nomad-sandbox-client`
  / `grove-nomad-sandbox-client`, config `~/.config/grove/nomad/sandbox-client.hcl`, node name
  `grove-sandbox-host`), because the server holds every client to introduction, its own included.
  The install mints its token and restarts it.

Nothing a VM's Nomad client needs to authenticate is in its Orchard spec, which every Orchard
worker and API caller can read. A shared VM's startup script carries only the CA certificate and
the TLS config, then waits (up to 30 minutes, `# grove:nomad-enrol wait`) before restarting Nomad.
Each reconciler tick in `grove serve`, the fleet **enrols** every running shared VM that needs it
over Orchard exec (`sudo -n /bin/sh -c …`, with everything secret on stdin, never argv). Only a
VM exactly as the reconciler would create it qualifies (its pool's image and scripts, on the worker
its name pins it to): any worker's Orchard credential can create VMs, and one that merely looks
like grove's gets nothing. Each enrolled VM gets:

- a client certificate of its own (`client.global.nomad`, which Nomad's role check needs, plus
  the VM's name as a DNS name and OU), valid **24 hours** and renewed after 12, with a new key each
  time. A renewal is written over the old files and Nomad is sent `SIGHUP`, which reloads them and
  reconnects (an established connection outlives its certificate; a new handshake does not). A
  certificate copied out of a VM is useless within a day;
- while its Nomad client isn't registered, an **introduction token** bound to the VM's name and
  to its pool's **node pool** (valid 30 minutes, Nomad's maximum; re-minted if the VM hasn't
  registered by then). The VM's Nomad config names that node pool, and the pool's jobs are pinned
  to it (`node_pool` in `grove-<kind>-<pool>`), so a VM can only ever be handed its own pool's
  jobs: unlike `meta.pool`, which a node sets for itself, the node pool is checked against the
  token by the server. grove creates the node pools; `default` and `all` are Nomad's own, so no
  fleet pool may be named either.

**Reaching the control plane through the worker.** A VM's Nomad client normally reaches the
control plane's RPC port through its host Mac's NAT. Some Macs' networks carry only the Mac's own
connections to the tailnet (the Tailscale app's tunnel, for one, drops vmnet's NAT), and a VM
there never joins: its client logs `dial tcp <control plane>:4647: i/o timeout`. So the worker's
credential broker also relays Nomad RPC on its port (3128 on the vmnet gateway): enrolment adds one
NAT rule inside each Linux VM that sends its port-4647 connections to the broker, which carries
them, still under the client's own mutual TLS, to the control plane's Nomad, the one destination
it knows from the worker's config. A worker whose broker is older keeps the direct path. A macOS VM
is relayed only when it can't open that connection itself: enrolment puts the control plane's
address on the guest's loopback, and launchd there (`com.grove.nomad-relay`) hands each port-4647
connection to `/usr/bin/nc` to the broker, run as `nobody`. Job users stay fenced off from it by
pf, like any tailnet address. The Map's "never joined" card says why a VM is out of Nomad: grove
refused to enrol it, enrolment failed, or the last error its Nomad client logged.

Enrolment state lives in `grove serve`'s memory: after a restart it simply enrols every VM again,
which renews its certificate. `grove fleet apply` creates VMs but doesn't enrol them; the running
`grove serve` does, within a tick. A VM that is never enrolled fails its startup script after 30
minutes, and Orchard's restarts then hand it to the reconciler's boot-loop rebuild. Orchard
restarts a VM onto a fresh clone of its image, without the files the last enrolment wrote, so
`grove serve` tells boots apart by Orchard UID and restart count and enrols a restarted VM again
on the next tick, and enrols again any enrolled VM whose node hasn't registered 5 minutes later.

Every tick, `grove serve` also takes a **roll call** of Nomad's live, eligible nodes against
Orchard's VMs, the one record of what grove created (the control plane's `grove-sandbox-host` is
left alone):

| Finding | What grove does |
| --- | --- |
| a node whose name is no VM in Orchard (a copied identity, or a VM deleted behind grove's back) | drains it |
| two or more nodes claim one VM | drains them all and deletes the VM, so it is rebuilt with a fresh identity |
| a node outside its pool's node pool | drains it and deletes the VM |

A drained node stays ineligible for good, across restarts and re-registrations: Nomad never
places another job there. A purge would not do: a live node comes straight back, within seconds,
on the identity it holds (`internal/install/nomadtls_integration_test.go` shows both). Its running
jobs keep the usual 2-hour drain deadline, but those of a VM deleted with `orchard delete` are
lost with it. Each one is logged as `roll call took a Nomad node out of service`, with the reason. Once
the node goes down, the down-node sweeper purges it.

Upgrading an existing control plane is re-running the installer. Nomad restarts onto TLS, the
server's old built-in client goes down (the reconciler purges it like any down node), and the
reconciler recreates every VM: a VM made before TLS can no longer register, so its startup script
reads as drifted. Jobs queue until the new VMs are up.

What each refusal looks like in a client's log, for debugging a VM that never shows up in
`nomad node status`:

| Log line | Meaning |
| --- | --- |
| `rpc error: stream closed` on `Node.Register` | the client has no TLS config (an old image or startup script) |
| `x509: certificate signed by unknown authority` | the client trusts another CA: the control plane's CA was recreated, so recreate the VM |
| `rpc error: Permission denied` on `Node.Register` | no introduction token, an expired one (older than 30 minutes), or one minted for another name |
| `introduction claims mismatch` in the server's log | the token names another node pool than the client's config: the VM is not the pool it claims to be |
| `tls: expired certificate` | the VM's certificate wasn't renewed: is `grove serve` running, and does `serve: fleet reconciler: enrolling VMs into Nomad failed` say why? |
| startup script fails with `the control plane never enrolled this VM into Nomad` | the same, for a VM's first enrolment |
| a Linux VM restarts (Orchard `restarts` going up) within seconds of `enrolled VM into Nomad`, and its client never tries TLS | a startup script from before v0.1.33: its login shell's `~/.bash_logout` (`clear_console`, which fails with no terminal) turned every finished script into exit status 1. Upgrade the control plane and restart `grove serve`: the new script reads as drifted and the VM is recreated |

`grove doctor` has a `nomad-tls` row: it fails when Nomad runs without mTLS and when a
certificate is within 30 days of expiry. grove's CA lasts ten years and the control plane's own
certificates two; renewing is re-running the installer (a new CA makes the fleet recreate its VMs).
VMs' certificates renew themselves, as above.

## The macOS guest's admin password

Tart's macOS images boot with `admin`/`admin`, and `admin` is a passwordless sudoer. A job that
knows that password (`su admin`, `ssh admin@localhost`, Screen Sharing, an `osascript … with
administrator privileges` prompt) is root in the VM, past the pf fence (which matches only the job
users) and able to read the Nomad node key, the introduction token and other jobs' secrets.

So every macOS VM gets its own admin password. Right before `CreateVM` the reconciler generates a
random one (24 bytes from `crypto/rand`), hands it to Orchard as the VM's `Password`, and fills it
into the first block of the startup script (`# grove:guest-password`). That block sets it through
`dscl .` on stdin (sudo logs argv, and `ps` shows argv to every user), naming the old password as
well, since `admin` holds the image's SecureToken and macOS refuses even root that change without
it (`eDSAuthFailed`). It then fails the script, so
the VM never takes a job, if `admin`/`admin` still authenticates. A planned spec never holds the
password, the API never returns it (`orchard.VM` has no password field), and drift detection
ignores its value. The only copies are in Orchard's VM record and the guest's own account
database.

Orchard's startup and shutdown scripts both log in with the VM's `Password`. On first boot the
guest still has `admin`, so the worker has to fall back to the image password. Workers built from
gm2211/orchard with that fallback advertise the `guest-password-rotation` capability. A worker
without it gets no macOS VM at all, because a VM left on `admin`/`admin` hands every job root:
`grove fleet plan` and `grove serve` report the macOS pool as blocked on that worker, and any macOS
VM already running there is deleted as `unsafe`. Linux VMs on the same Mac are unaffected. Once the
worker is upgraded, the fleet creates its macOS VMs on the next tick. To upgrade a worker, upgrade
grove on the Mac and re-run the worker install. It rebuilds Orchard at the pinned commit (see
"Upgrading") and restarts the worker:

```sh
brew upgrade grove && grove install --role worker
```

Linux pools keep the image password: their jobs run in containers that the egress fence keeps
off the VM's own addresses. A pool that sets its own `password` in fleet.yaml has already replaced
the image's, and is left alone.

A VM that reboots comes up at the login window, because the image's auto-login password no longer
matches. Nothing grove runs needs a GUI session.

The password is not the only lock. Before any job can start, every macOS guest, shared or sealed,
also closes the ways a job user could use it (`macosLockdownScript`, `internal/fleet/lockdown.go`):

- **su and login** authenticate only a caller already in the admin group: a `pam_group ... ruser`
  line (`# grove`) goes ahead of the other auth modules in `/etc/pam.d/su` (after `pam_rootok`, so
  root still su's) and `/etc/pam.d/login`. `sudo`, which Orchard and grove use as admin, has its
  own PAM file and is untouched.
- **SSH**: the job users' pf anchor (`com.apple/grove-jobs`) refuses their TCP connections to port
  22 anywhere, the VM itself included. A sealed guest gets an anchor with just that rule.
- **Privilege prompts**: the `system.privilege.admin` authorization right (`osascript ... with
  administrator privileges`, `AuthorizationExecuteWithPrivileges`) is set to `deny`.

A step that fails stops the startup script, so the VM takes no job, and Orchard restarts it.

## Upgrading grove on a machine

Nothing to do where grove is the user's own binary (a release tarball in `~/.local/bin`, as on the
control plane): `grove serve` and the worker's broker check for a newer release hourly and, while
no job is pending or running and no Mac is waiting on a join approval, install it (verified against the release's `checksums.txt` and against its signed build
provenance: only a build the release workflow made from a commit on `main` is installed, and there
is no switch to skip that; the old
binary stays beside it as `grove.<version>.bak`), re-run the worker install with it (`--no-sudo`:
a changed root step is printed in the log, never run), and restart themselves. `grove update`
does it on demand, `grove update --check` only looks. Turn it off with `update: {auto: false}`
in config.yaml.

On a fleet that always has a job, `grove serve` waits 30 minutes for a moment without one and then
updates anyway. It hands the jobs' credentials to the new version in memory, so waiting and running
jobs keep them; for a few seconds nobody can submit a job, and `--follow` drops off. It still waits
while a private job is around or a Mac waits on a join approval.

Where grove is Homebrew's, the brew user runs `brew upgrade grove`; the daemons notice the newer
binary within ten minutes and restart onto it by themselves once idle. A worker whose user can't
upgrade Homebrew (argos, with the brew prefix owned by an admin) is updated from the control plane
instead, below. To roll back, move `grove.<version>.bak` over `grove` and set
`update: {auto: false}`.

`grove doctor` has a `grove-version` row that says when a newer release is out. At a terminal, when
that is all it finds, it asks "Update now?" and, on yes, does only the update: the same verified
install as `grove update`, `brew upgrade gm2211/grove/grove` for a Homebrew grove this account can
upgrade, or this user's own copy (`~/.local/bin/grove`) for a worker whose user can't. Then the new
grove's doctor checks again. `grove doctor --fix` updates the same way before its other fixes. A
failed look-up (no network) is a warning, never a failure.

### The order of updates

A new release reaches the fleet in this order: one worker, then the others one at a time, then GPU
nodes and the control plane. The worker on the control plane's own machine goes last of the workers,
since both run the same binary. Each step waits until the control plane's test job has run on the
worker before it. VMs still booting after the update get 20 minutes to come up. If the job fails
there, the rollout stops: the other machines stay on the version they have, the worker shows as a `job-check-failed` problem, and the next release starts
again with the first worker. The log of `grove serve` says what a rollout waits for (`rollout: waiting`).
`GET /api/v1/fleet/rollout` (any reader) says the same as data: the release being moved, each
worker's place in the order, what it waits for, which machine stopped it and why, and the control
plane last. Argos's "Update Grove everywhere" screen reads it.

- Offline, paused and snoozed workers, and those with `update.auto: false`, are passed over. One that
  comes back updates then.
- A worker that has not updated 6 hours after its turn came is passed over too.
- A worker on which the test already failed before the update does not stop the others, but at least
  one worker must pass before the control plane moves.
- A worker that can't reach the control plane after its broker started stays on its version.
- `grove worker update <name>` updates that worker at once, whatever the order.

The order can only hold an update back. Each machine still installs only the latest verified release.

**A worker goes back by itself.** Once the test job has run on a worker, it keeps a copy of the grove
it runs, in `worker-guard/` in its config directory. If no test job runs for 30 minutes after a
later update, the worker waits until it is idle, puts that copy back, re-runs its own worker install
(which rewrites the setup files the failed version wrote) and restarts. It then skips the failed
version, and so does the rollout, until a newer release. The control plane only says whether jobs
run there: the worker alone knows which version it goes back to. A worker whose grove is Homebrew's
is left as it is. `GET /fleet` lists a worker that went back as a `went-back` problem until it runs a
newer release.

**The owner's key.** Going below that oldest version, or sending several workers back at once, takes the
fleet owner's fingerprint. The key is made in the Secure Enclave of the owner's Mac and can't leave it;
the files ssh-keygen writes are only a reference to it. No password or key is stored anywhere.

1. Once, on a Mac with Touch ID, make the key and write its reference:
   `sc_auth create-ctk-identity -l grove-owner -k p-256-ne -t bio`, then, in a folder to keep it in,
   `ssh-keygen -w /usr/lib/ssh-keychain.dylib -K -N ""`.
2. On each worker, as its user: `grove owner trust "<the line in the .pub file>"`. This can only be done
   on the worker itself; a control plane can't add a key.
3. When it is needed: `grove owner go-back <worker>... --to <version> --key <the file without .pub>`.

The control plane passes the order on but can't make, change, extend or repeat one. Each worker checks the
signature, follows the order once, and installs the older release only with its checksum and build
provenance verified. An order is good for two hours (`--for`, at most 24). The version it left is not
installed there again; the next release is. A release from before 0.1.109 doesn't remember that, so
update such a worker forward again before the order expires, or turn its updates off (`update.auto: false`).

**The oldest version to go back to.** Each release names the oldest grove a machine may go back to
from it (`install.OldestSafe`), for workers and the control plane alike. Raise it in the release that
fixes a hole, so that going back never reopens it. It is compiled into the release, so its build
provenance covers it and the control plane has no say in it.

### Updating workers from the control plane (no SSH)

Each worker's broker reports which grove it runs on its 30-second poll of the control plane. The
Map shows it (`grove on <worker>`, flagged when it trails the control plane's), and so does
`grove worker ls` (GROVE column). To update now instead of waiting for the hourly round:

- the Map: select the worker (or one of its VMs) and press **Update grove**, or, with nothing
  selected, **Update grove everywhere** (looks for a release now; machines then update in order);
- the CLI: `grove worker update <worker>...`, or `grove worker update --all`.

The request names no version and carries no code: the worker looks up the latest release on GitHub
itself and installs it only if it is newer and its checksum and build provenance verify, exactly
as its hourly round does. It waits until no job runs on that Mac (below), then restarts. The request is
dropped once the worker reports a look-up or a new version, or after 24 hours. Only an operator
can ask, and only a broker credential bound to its machine is asked.

A worker running Homebrew's grove that its user can't upgrade installs its own verified copy at
`~/.local/bin/grove` instead and re-runs its install, which points its LaunchAgents (or
LaunchDaemons) at that copy and restarts them; from then on it keeps itself current like any other.
A rootless worker (LaunchAgents) switches by itself. One with LaunchDaemons needs an admin once:
the Map then says so, and `grove doctor --fix` on that Mac does it. A worker on a grove older than
0.1.76 doesn't report or listen yet: bring it to 0.1.76 once by hand (`brew upgrade grove` and
restarting its worker, or `grove update`), and every later update can come from here.

A restart of the Orchard worker loses a keychain unlock typed into the Map (it lives in that
process's session), so a Mac that relies on it needs the unlock again after an update that changed
the worker wrapper, the Orchard build or the Tart its Grove Tart copy is made from.

What a worker's broker does on its own (an update, the restart onto a new grove, going back to an
earlier one) waits until no job runs on that Mac. The control plane says so in the answer to each
poll, and a job still being set up (pulling its image) counts. Grove can't keep new jobs off a Mac
meanwhile, so after two hours of waiting it goes ahead. A Tailscale update you asked for waits the
same way, but for up to 24 hours: its restart drops the tailnet under a job's VM for a moment, and a
Mac that is always busy still gets security fixes. When an answer can't tell, the last one holds for
two minutes. With no word from the control plane (an older one, or out of reach) the broker waits
only for jobs that use a credential. A job placed after the wait ends can still be cut off. A command
run on the Mac (`grove update`, `grove install`) acts at once.

### Updating Tailscale from the control plane

Each worker's broker also reports its Mac's Tailscale on that poll: the variant (standalone app,
App Store, Homebrew), the version tailscaled runs, its own auto-update setting and the latest
stable release from pkgs.tailscale.com (Tailscale's coordination server says nothing useful to
Homebrew's build, so grove never relies on it). `grove serve` reports the control plane's machine
the same way. To update:

- the Map: select the worker and press **Update Tailscale**, or, with nothing selected,
  **Update Tailscale everywhere**;
- the CLI: `grove worker update-tailscale <worker>...`, or `--all`;
- the API (Argos): `POST /api/v1/workers/{name}/tailscale/update`, `POST /api/v1/fleet/tailscale/update`,
  operator scope.

The request names no version and carries no code. The worker waits until no job runs on its Mac
(tailscaled's restart drops the tailnet for a moment), then hands it to the Mac's root
helper, which works out everything else itself, as root, from what is on disk:

| Variant | What the helper does |
|---|---|
| Standalone app (`io.tailscale.ipn.macsys`, what `grove setup` installs) | reads the latest version from pkgs.tailscale.com's index, downloads `Tailscale-<version>-macos.pkg` from there, and installs it with `installer` only when Apple's `pkgutil --check-signature` says it is signed by `Developer ID Installer: Tailscale Inc. (W5364U7YZB)`, chained to Apple Root CA, and notarized. The same pkg the app's own updater and the tailscale-app cask install. Never an older version. |
| Homebrew (`homebrew.mxcl.tailscale` LaunchDaemon) | `brew upgrade --formula tailscale` as the Homebrew prefix's owner (never as root), keeping the old keg, then restarts the daemon; if the new tailscaled doesn't start, points the formula back at the old keg and restarts that. |
| Mac App Store | nothing: only the App Store updates it. The Map says so. |
| Linux control plane | as root, Tailscale's own `tailscale update --yes` in a `systemd-run` unit of its own (so restarting tailscaled can't kill the package manager); without root, the request turns on Tailscale's own auto-update instead. |

The update runs on the machine itself, so a tailnet that drops while tailscaled restarts strands
nothing: the helper finishes, checks the daemon came back, and the next poll reports the result
(`updateResult`, or `updateError`). The trust in what gets installed is Tailscale's signature (or
Homebrew's, as at every boot), never the worker user's. When the control plane runs on a worker's
Mac (the same Tailscale node), "everywhere" asks that worker once.

A Mac whose root helper predates this (it reads requests up to version 2), or that has none, shows
the command to run once in a terminal on that Mac instead of the button: plain `grove doctor --fix`
once that Mac has grove's shim (below), else the full form, e.g. `sudo -iu argos
/Users/argos/.local/bin/grove doctor --fix`, from any admin account. It asks for an admin's password
once and installs the current helper, and the shim with it. That is the one admin
step: grove never stores a password to do it for you.

### `grove` from any account on a worker Mac

A non-admin worker user's grove lives in its own home (`~/.local/bin/grove`, which it keeps
current itself), on no other account's PATH, and `sudo su <worker>` keeps the caller's HOME, so even
the worker's own shell can miss it. The root part of `grove doctor --fix` therefore installs a
root-owned shim at `/usr/local/bin/grove` (on every account's default PATH): typed by the worker
account it runs that grove; typed by any other account, root included, it runs it **as the worker
account** through `sudo -u <worker> -H` (your own password, as for any sudo). It never runs the
worker's grove as anyone else, because the worker user can rewrite that file. So `grove doctor
--fix`, `grove update` and the rest work as typed from any account. A grove already at that path
that isn't grove's shim (Homebrew's, on an Intel Mac) is left alone.

## Releases

Nobody tags a release. When CI is green on main and the commit changes what a release ships (the Go
code, the UI, the job templates, the install script, the release config),
`.github/workflows/autorelease.yml` tags the next patch version and runs the release for it. A new
minor or major version is still a `v*` tag pushed by hand; automatic releases continue from it.

## Rolling a new image

Pool images (`ghcr.io/gm2211/grove-{linux,macos}-worker:latest`) are Packer-built under `images/`.
After pushing a new tag:

1. Update the pool's `image:` in `~/.config/grove/fleet.yaml` on the control plane.
2. Either wait for TTL-driven recycling to pick it up naturally, or recycle pool VMs immediately
   (`POST /api/v1/vms/{name}/recycle` per VM, or delete them directly, which cuts off their jobs).
   You need do neither: the reconciler notices spec drift, replaces each idle VM at once and each
   busy one when its job is done (below).

**Changing or shrinking the fleet does not cut jobs off.** A VM that no longer matches `fleet.yaml`,
or is no longer wanted (a paused or snoozed Mac, a smaller `perWorker`, a changed `workerSelector`, a
removed pool), has its Nomad node drained while it runs a job and goes once idle; Nomad stops what
is still running 2 hours after the drain. VMs deleted for safety (a Mac that can't run the pool
safely, a blocked pool) and VMs of a Mac grove no longer sees (removed, or cut off) go at once.

`grove fleet plan` shows a waiting VM as `~ wait`, `grove serve` logs it once, and
`GET /api/v1/fleet/reconcile` lists it under `lastPlan.waiting`. Changing the spec back (or resuming the Mac) makes the
node take jobs again. To replace it now, delete the VM. A `grove fleet apply` that can't read
Nomad says so and replaces at once. Without Nomad mutual TLS and a token nothing waits.

**An image that can't be pulled does not take the pool down.** If the image a pool names can't be
pulled (never pushed, deleted, a registry login that doesn't cover it), `grove serve` puts the pool
back on the last image a VM of it ran, which the worker still has in Tart's cache, and keeps taking
jobs. It tries the named image again after 30 minutes, then at doubling intervals up to 6 hours
(each try recycles one VM), and moves the pool over by itself once a VM runs it. Changing `image:`
is tried at once. `grove fleet plan`, the serve log and `GET /api/v1/fleet/reconcile` (`fallbacks`)
say when a pool is on its last good image and why. The memory is `images.json` next to
`devices.json` (image names and Orchard's messages only). A pool that has never run anything has no
image to fall back to: its VM shows as `image-unavailable` and is retried every 10 minutes.

## Where pools run: every Mac that is up and can get the image

A pool names what a job asks for (`linux`, `macos`), never a Mac. `grove serve` runs each pool on
every Mac that is online, unpaused and able to get the pool's image, and that set changes by
itself as Macs sleep, reboot, leave and come back. A Linux pool is a Linux VM on a Mac: any Mac
runs one, so with `minPerWorker: 0` (the starter fleet, for both `linux` and `macos`) VMs exist
only on the Macs that have that pool's jobs waiting, and go after 15 idle minutes. A VM that never
joined Nomad, or whose node went away with no job on it, counts as idle from 10 minutes after it
was made, so it can't hold a pool above zero. The first job after a quiet spell waits for a VM to
boot. An older grove's starter fleet kept one macOS VM up on every Mac (`perWorker: 1`); `grove
serve` moves an unedited one to `minPerWorker: 0` / `maxPerWorker: 1` when it starts (and so after
its self-update), and an edited one is yours to change the same way.

**grove learns which Macs have a pool's image.** When a Mac fails to get it ("failed to clone",
"failed to pull") while another Mac runs it, or while it is a local Tart VM (a name with no `/`,
which only the Mac that built it has), the pool stays off that Mac and tries it again after 30
minutes, then at doubling intervals up to 6 hours. Once a VM of the image runs there, the Mac is
back for good. A VM of the pool still running a job on such a Mac stays until the job is done.
`grove fleet plan`, the serve log and `GET /api/v1/fleet/reconcile` (`imageMissing`) list the Macs
a pool is off and why; the memory is `images.json`. `GET /api/v1/fleet` keeps each in
`problems` as `image-unavailable`, and such a Mac reports no VM slots until one of its VMs runs. With no Mac left that has the image, the pool
has no worker, and its jobs fail saying so (docs/JOBS.md "A job runs on its pool's OS, or not at
all"); they never run on macOS instead. So a pool
on a local image needs no pin: it stays on the Mac that built the image, and spreads to every Mac
once the image is pushed to a registry and fleet.yaml names that.

Don't pin a pool to a Mac. A `workerSelector` naming one Mac (`host: studio`) stops the pool
whenever that Mac is away, and `grove serve` warns about it; keep `workerSelector` only for a
capability some Macs lack (`arch: arm64`). `preferWorkers`, a soft pin in an earlier grove, is
ignored with a warning. Jobs that were running on a Mac that left are rerun elsewhere
(docs/JOBS.md "When a shared pool's VM or Mac goes away").

## Pausing a Mac

To stop work landing on a worker (maintenance, moving it, thermal issues):

```
grove worker pause <name>      # POST /api/v1/workers/{name}/pause
grove worker resume <name>     # POST /api/v1/workers/{name}/resume
```

A paused worker keeps no idle VMs. The fleet reconciler no longer plans VMs for it, so on its next
tick (30 seconds) it drains each of that Mac's Nomad nodes, deletes the idle VMs, and deletes each
busy one once its job is done (2 hours at the latest). Resume it and the reconciler builds the VMs
again, and a VM still waiting takes jobs again.

Why a pool of one worker fails fast: if every worker matching a pool is paused by an operator or
by health, and nothing else could run its jobs, those jobs are failed after about 3 minutes with
a message naming the workers and why each is paused. A snooze (below) is the exception: jobs wait.
A pool with another free worker never fails because one is paused.

Pause and resume go through the control plane's API when `server.url` and `server.token` are set
on the machine, which records why the worker is paused (see below); otherwise `grove worker`
talks to Orchard directly and warns that no reason is on record.

## An overloaded Mac

A worker Mac often does other work too: the control plane, an agent's own builds, someone's desktop.
Its broker reports every 30 seconds how loaded the whole Mac is, and grove holds back from one that
has too much to do:

| | Overloaded, for 2 minutes | Calm, for 10 minutes |
|---|---|---|
| 5-minute load average | 3.5 or more per core | under 2 per core |
| Memory | pressure critical, or pressure at warning with as much swapped out as the Mac has memory | pressure normal |

Any one of the left column is enough; coming back needs all of the right one. For example, a 10-core,
32 GB Mac at load 50 with 50 GB swapped out is overloaded on both counts.

While a Mac is overloaded it is treated like a snoozed one: no new job lands there, its idle shared
VMs are removed (which gives their memory back), and a busy VM goes once its job is done, after 2
hours at the latest. It takes jobs again by itself. If it is overloaded again within 2 hours of
coming back, it must stay calm twice as long: 20 minutes. Sealed pools are left alone, and a
Mac that reports nothing (an older grove, or the first minutes after the control plane restarts) is
not held back.

The pool runs on its other Macs. A job that has to wait shows why (`waiting for a free macos worker
(overloaded: studio: load 51 on 10 cores)`), and its 30 minute pending timeout starts when the overload
ends, or 2 hours after it was submitted if that comes first. The Map shows the Mac as overloaded, and
`GET /fleet` carries `overloaded` (since when, and why) on the worker, so another scheduler on that Mac
can hold back as well: grove can only stop its own work.

## Snoozing your own Mac

When the Mac you work on is also a worker, snooze it to protect its CPU and GPU for a while:

```
grove worker snooze                       # this Mac's worker, 2 hours
grove worker snooze --for 90m --note "zoom call"
grove worker snooze --until 18:00         # local time; a time already past means tomorrow
grove worker snooze --now                 # also move running build/shell jobs elsewhere
grove worker wake                         # end it early
grove worker ls                           # SNOOZED column;  grove status lists "snoozed: <w> until HH:MM"
```

A snooze lasts at most 24 hours (the server enforces it) and ends by itself: the worker is
resumed when it lapses. While it runs the worker is paused, so its VMs drain and are removed
exactly as for a pause (a busy one once its job is done), and the Nomad nodes are drained at once
rather than on the next tick.

Jobs do not fail because of a snooze, and the queue belongs to the pool, never to one worker:

- Workers of a pool are interchangeable. A queued job goes to whichever matching worker frees up
  first; a snoozed worker holds nothing.
- A job waits for the snooze to end only when no other worker could ever run it (a macOS job,
  and the snoozed Mac is the only Mac). It is accepted and stays `pending` with
  `pendingReason: "queued: workers for pool macos snoozed (<host> snoozed until HH:MM)"` and a
  `queuedUntil` time; it is never refused at submit.
- If other workers exist but are busy, the job is not tied to the snoozed one. Its reason reads
  `waiting for a free macos worker (<host> snoozed until HH:MM)`, and its 30 minute pending
  timeout counts from the end of the latest snooze among the pool's workers, so a snooze can
  never get a queued job marked lost.
- Sealed pools behave alike: a job waiting for a VM while every machine is snoozed logs
  `pool X: all machines snoozed until HH:MM; waiting`, and its no-VM timeout starts when the
  snooze ends.

The Mac's nodes are drained, so no new job lands there, and each VM is removed once its job is done
(2 hours at the latest). With `--now`: build and shell jobs on the
worker (the ones `retryLost` allows, true by default for them) are redispatched to the same pool,
with nothing pinning them to the old worker, and the old copy is stopped and purged (the job
shows `evictions`); a sealed pool's job is stopped and rerun in another machine's VM, recorded
as an `evicted` attempt. Agent jobs are never interrupted: they stay running and are reported
as `leftRunning`, and their VM goes once they end. An evicted attempt is not a loss: it does not count toward quarantine, the 3
attempts, or the machine-health rules.

How a snooze coexists with other pauses. Orchard has one pause bit per worker; the control plane
records why it is set in `pauses.json` next to `devices.json` (reasons: snooze, health, operator).
The bit is set exactly while any reason is. A snooze ending, or `grove worker wake`, clears only
the snooze reason and resumes the worker only if none remain, so:

- `grove worker resume` does not end a snooze ("still snoozed until HH:MM; grove worker wake");
  `wake` does not clear an operator or health pause, and says what still holds the worker.
- A pause already in Orchard that grove has no record of is kept as an `external` operator
  reason and is never resumed by a snooze.
- If the machine-health monitor pauses a snoozed worker, the health reason is recorded too, so the
  Mac does not return to work when the snooze lapses.
- The control plane re-applies the pause if something resumed a snoozed worker in Orchard.

Setting up the credential. Snoozing is open to the operator and to a credential holding
`worker:snooze:<worker>` (that worker only; it can do nothing else). A Mac approved through
`grove setup` is granted that scope for itself. For an existing Mac, on the control plane:

```
grove access issue --name g-macbook-m5.local-owner --scope read \
  --scope worker:snooze:g-macbook-m5.local --expires-in 180d
```

then on the Mac you work on (the worker's name is in `grove worker ls`):

```
grove config set server.url http://<control plane>:6120
grove config set server.token -          # paste the token, then Ctrl-D
grove worker snooze
```

If the Mac's `worker-identity.json` names the worker, or the credential holds a single snooze
scope, no worker name is needed. A worker's own Tailscale identity is still refused by the API
(its jobs share it), so use this credential rather than the tailnet. A 403 from `grove worker
snooze` prints the exact `grove access issue` line to run. `grove worker snooze` never changes
the local `server.token` for other uses: use a separate GROVE_CONFIG if that Mac also needs the
operator credential.

## Emergency cutoff (the kill switch)

When something is wrong enough that no node should talk to the control plane any more (a worker
Mac you think is compromised, a credential you think leaked, a job doing damage), cut every node
off at once:

```bash
grove cutoff                 # asks you to type CUT OFF; --yes skips it, --reason "..." keeps a note
grove cutoff status          # what is still cut off
```

The same switch is in the panel (Settings → Emergency cutoff, type `CUT OFF`), in Argos, and over
HTTP: `POST /api/v1/emergency/cutoff` with `{"confirm": "CUT OFF"}`. In one go, the control plane:

1. records the cutoff (`cutoff.json` next to `devices.json`, mode 0600): from here on the fleet
   reconciler doesn't see the severed workers, so it places no VM on one and enrols none of its
   VMs into Nomad (no certificate, no introduction token), even if its Orchard worker reconnects;
2. drops every join request, approved or not, and every keychain password waiting for a broker;
3. revokes every node's credentials: each worker's broker and client credentials, every client
   Mac's `grove setup` credential, and older credentials named after a worker. Requests they hold
   open (a log stream, a broker poll) are ended there and then. A node that tries again gets a 401
   that says it was cut off and how to come back;
4. cancels every pending and running job, so no broker is ever handed a job's tokens again;
5. revokes every VM's Nomad token and drains every VM's Nomad node (not the control plane's own);
6. pauses every Orchard worker (an operator pause reason, `emergency-cutoff`) and deletes every VM.

Steps never stop on an error: each one runs, the report lists what failed, and running it again
retries (it is idempotent). The operator token, and credentials you issued that are no node's (an
orchestrator's `dispatch`, Argos's `emergency:cutoff`), keep working, so you can watch and let
machines back in. A worker Mac's Tailscale identity is refused while it is cut off, whatever the
tailnet policy grants it, and `grove worker resume` refuses it (409).

**Coming back is per machine, on the machine.** There is no "undo" on the control plane, on
purpose. On each Mac you want back, run `grove setup` (on the control plane's own Mac,
`grove install --role worker`) and approve its join (`grove join approve CODE` or the panel). The
same Mac its broker was bound to re-joins without `--replace`; any other machine asking for that
name needs `--replace`, as always. Approval re-admits the worker and resumes it when the cutoff's
pause is its only reason, and the reconciler gives it VMs on its next tick. `grove cutoff status`
shows each worker as `back since …` once it is in. The cutoff is over when every worker is back.

What the control plane can't revoke by itself, and what stops it anyway:

- **Each worker's Orchard account.** grove's Orchard login has no `admin:write`, so it can't delete
  service accounts. The Orchard worker can keep (or re-)registering with it, but grove hides it
  from the reconciler, so it gets no VM and nothing to run. To delete the accounts too, use an
  Orchard admin context (see "Deleting the bootstrap admin service account" for how to get one):
  `orchard list service-accounts`, then `orchard delete service-account grove-worker-<name>-…`.
  `grove setup` issues a new one when the Mac re-joins.
- **A VM that could not be deleted** (its worker was offline) keeps its Nomad client certificate
  until it lapses, at most 24 hours. It gets no new one, no Nomad token, and its node is drained.

For a dashboard that should be able to pull the switch without the operator token, issue it the
narrow scope (it reaches `/emergency/cutoff` and nothing else; `spec/lean` proves it):

```bash
grove access issue --name argos-killswitch --scope emergency:cutoff --expires-in 180d
```

## Removing a worker Mac

Pause the worker first (`grove worker pause <name>`, above; a snooze also frees it, but only
temporarily and it would resume) and let its jobs drain: uninstalling stops the Orchard worker,
and the VMs it runs stop with it.

On the worker Mac, as the worker user:

```
grove uninstall --role worker --dry-run     # every step, nothing changed
grove uninstall --role worker
```

or, from an admin account, for a standard worker user (one sudo password prompt, like
`grove setup --user`):

```
grove uninstall --role worker --user argos
```

What it does, in this order:

1. **As root, in one script** through one `sudo` (or printed as one block for an admin when this
   user can't sudo; run it, then re-run the same command): boot out and remove
   `/Library/LaunchDaemons/com.grove.orchard-worker.plist`, `com.grove.broker.plist` and
   `com.grove.pf-vm.plist`, then flush the pf anchor `com.apple/grove-vm` (the Mac's own
   `/etc/pf.conf` is untouched). `--restore-sleep` adds `pmset -a disablesleep 0`; without it the
   Mac stays awake, since its owner may want that anyway.
2. **As the worker user**, only once the root steps are done (so the daemons never restart into a
   missing wrapper or credential): `~/.config/grove/{launchd,pf,credentials,run-orchard-worker.zsh}`
   and the `registry-login.*` markers, `~/Applications/Grove Orchard Worker.app`, the
   `~/.local/bin/orchard` symlink (only while it points into that app), any LaunchAgents an older
   grove left in `~/Library/LaunchAgents`, and the worker and broker logs in `~/Library/Logs/grove`.
   `config.yaml` stays unless `--purge`.

With `--user`, the admin's grove renders the root script itself (it names only fixed system paths)
and then runs the worker user's half as `sudo -n -u argos -H grove uninstall --role worker
--from-admin`; nothing that user's process prints or writes becomes root script text. Homebrew,
Tart and Tart's VM images (`~/.tart`) are left alone; `tart list` / `tart delete` clean those up.
Re-running after a full uninstall changes nothing.

The control plane is not told: a worker holds no credential that may revoke itself or delete
Orchard records. The command ends by printing what to run on the control plane as its operator:

```
orchard delete worker <name>
orchard list service-accounts      # then: orchard delete service-account grove-worker-<name>-<suffix>
grove access list                  # then: grove access revoke <id>, for each device named <name>
```

Re-installing the Mac under the same name instead (`grove setup`) needs none of the `grove access`
part: once the new join finishes, the control plane revokes that name's earlier join credentials
itself. The old Orchard service account stays until you delete it.

On a Mac whose Homebrew belongs to an admin, the worker user only trusts the taps grove installs
from (trust is per user, in `~/.homebrew/trust.json`); tapping one that isn't there yet still needs
the Homebrew owner.

## Rotating the operator token

`server.token` in the control plane's `credentials/server` is the operator credential: it never expires,
and anything that holds it can approve joins, recycle VMs, arm private-repo sourcing and issue
other credentials. Rotate it when it may have been seen (a shell history, a screen share, a
decommissioned laptop) and on whatever schedule you rotate other long-lived secrets:

```bash
# on the control plane, as the user grove serve runs as
grove token rotate                 # prints the new token to stdout, once; guidance to stderr
# then make the running server take it up (the command prints these too):
launchctl kill SIGHUP gui/$(id -u)/com.grove.server      # macOS
systemctl --user kill -s HUP grove-server.service        # Linux
grove access list                  # answers: this machine's CLI is on the new token
```

`grove token rotate` generates 256 random bits, writes them to `credentials/server` through a temporary
file and a rename (mode 0600; the replacement is atomic), and refuses to run
on a machine whose config has no `server.listen`, i.e. that isn't the control plane.

Until `grove serve` re-reads the config it still accepts the **old** token and not the new one.
On SIGHUP it reloads only the operator token: the old one stops working with the next request,
nothing else is re-read, and jobs keep running with their credentials. A reload that finds no
token or an unreadable config changes nothing and says so in the server log. Restarting the
server (`launchctl kickstart -k gui/$(id -u)/com.grove.server`, `systemctl --user restart
grove-server`) works too, and is the only way for a `grove serve` older than this command, but a
restart forgets the broker's in-memory entries, so running jobs' submitters have to send their
credentials again ("The credential broker").

What holds a copy of the operator token:

- **On the control plane, only `credentials/server`.** The launchd plists and systemd units grove
  renders carry no token, and nothing else in `~/.config/grove` or the Keychain holds it. Every
  grove command there (`grove join approve`, `grove access …`, `grove sandbox run`, `grove
  doctor`) reads the credential when it starts, so it is on the new token at once. A long-running
  `grove mcp` on the control plane read the old one at start: restart it.
- **Anywhere you copied it.** A machine installed with `grove install --role client --token …` or
  `grove config set server.token`, a CI variable, a script, the token field of the web UI in a
  browser (it keeps it in that browser's local storage). Those get a 401 after the reload. Give
  each the new token (`grove config set server.token -` and paste), or better, stop giving them
  the operator token at all (below).

Not affected: device credentials (`grove setup`, `grove access issue`), broker credentials,
Tailscale-identity grants, and the Orchard, Nomad and enrolment tokens in their own files.

**Day to day, don't use this token.** Grant `operator` to a tagged admin device in the tailnet
policy instead ("Tailscale identity instead of tokens"):

```jsonc
"grants": [{
  "src": ["tag:grove-admin"], "dst": ["tag:grove"], "ip": ["tcp:6120"],
  "app": {"github.com/gm2211/grove": [{"scopes": ["operator"]}]}
}]
```

That device then needs no secret at all: its access is its WireGuard identity, removing the tag
or the node ends it within 30 seconds, and there is nothing to leak or rotate. Tag a machine
that is not an Orchard worker (grove refuses Tailscale identity from worker Macs). Orchestrators
and scripts get scoped, expiring device credentials ("Credentials for orchestrators and
scripts"). The bearer token then only matters for commands run on the control plane itself and
for recovery, and can be rotated freely because nothing else depends on it.

## Rotating the registry token

If workers log in to `ghcr.io` (rather than the packages being made public — see docs/IMAGES.md
"Packages are private by default"), rotate that token like any other credential:

1. On GitHub, revoke the old PAT (**Settings -> Developer settings -> Personal access tokens**) and
   mint a new one with the same minimum `read:packages` scope.
2. Copy it, then on each worker, as the macOS user the worker runs as:

   ```bash
   pbpaste | grove registry login --user <github-username>
   ```

   It always logs in again, even when the user hasn't changed: `tart login` overwrites the
   previous credential in that user's keychain, and grove rewrites the worker's own copy
   (`~/.config/grove/credentials/registry`, 0600) and restarts the running worker onto it. The
   token comes from stdin (or
   `$GROVE_REGISTRY_TOKEN`), never an argument. The marker
   (`~/.config/grove/registry-login.ghcr.io`) records only the user and registry, not the token or
   its age, so nothing nudges you to rotate on a schedule.
3. `grove doctor`'s `registry-login` check confirms the marker is present; it can't (and doesn't
   try to) verify the *new* token actually works, since verifying would mean pulling a many-GB
   image (see docs/IMAGES.md "Size expectations") — the first real signal is the next VM the fleet
   reconciler creates (`grove vm ls`'s STATUS column) or the worker's Orchard log.

## Pulling private images on the Linux pools (arming, rotating, turning it off)

A Linux job runs in a container the VM's docker pulls: the pool's `runnerImage` and, for a job with
an `environment`, its image. A private image (`ghcr.io/gm2211/argos-ci`) fails with an
authorization error unless the VM has a login. Arm one through the control plane; there is no
config.yaml key or environment variable for it, and it is separate from `grove registry login`
(which logs a worker *Mac* in for the Tart VM images):

```bash
# GHCR needs a classic personal access token with ONLY the read:packages scope
pbpaste | grove registry pull enable --user gm2211 --repo gm2211/argos-ci
grove registry pull status      # registry, user, repos and a token fingerprint, never the token
grove registry pull disable     # wipes it from the control plane and, next tick, from the VMs
```

- The token comes from stdin or `$GROVE_REGISTRY_TOKEN`, never an argument. `--repo owner/name`
  (repeatable, `owner/*` allowed) is required and `--registry` defaults to `ghcr.io`.
- **What the token can read.** GHCR takes only classic tokens, and a classic `read:packages`
  token reads every package its account can, not only the repositories `--repo` names: the scope
  limits which VMs grove gives it to and which images grove asks for, not the token. To limit the
  token itself, make it on a GitHub account that can read only those packages (a machine account
  invited to just them), and give it an expiry.
- Applying it: within one fleet tick, `grove serve` writes `/etc/grove/registry/config.json`
  (root:root, 0600, in a 0700 directory) into each running Linux VM, over Orchard exec with the
  secret on stdin only. A VM gets the login only if its pool's `runnerImage` or `environments.allow`
  names a repository in scope; every other Linux VM is given `{"auths":{}}`. The tick that
  follows arming, **rotating** (run `enable` again with the new token) or `disable` pushes the
  change; an unchanged login is not pushed again. A new VM is covered when it first enrols. VMs
  created before this release are recreated once for the new startup script.
- The login is not part of any job: not its spec, `env_json`, meta, record or logs, and a job's
  script never sees it. It sits on the VM's disk for as long as the credential is armed, readable
  by root only, so pools that run untrusted code in the image get it only if you list their images
  in scope. Use a token that can read only those packages.
- Environment images may be given as tags: the control plane resolves the tag to a digest with
  this same credential at submit (docs/JOBS.md "Job environments"). With nothing armed that works
  for public images only.
- Worker Macs' VM images use the same credential. The Orchard worker pulls a pool's Tart image
  (`ghcr.io/gm2211/grove-macos-worker@sha256:…`) on the host before any VM exists, so the broker
  can't help; instead the worker's wrapper fetches the login from the control plane at start
  (`GET /broker/entries?vmImagePull=1` with the worker's own broker credential) and exports it
  into the Orchard worker's environment only. The worker's Tart shim asks again just before each
  pull, or clone from a registry, so one failed answer doesn't last. Add the image repositories to the scope, without
  re-entering the token:

  ```bash
  grove registry pull scope --add gm2211/grove-macos-worker
  grove registry pull scope --remove gm2211/grove-macos-worker
  ```

  A worker is handed the login only when every VM image of the pools that select it is on the
  armed registry host (Tart would present it to any host; a name with no "/" is a local VM name, which Tart clones without a registry, so it is ignored; any other name without a parsable registry host, such as "internalreg/foo", withholds the login) and at least one is inside the scope. A
  job or VM identity never gets it. **Rotation:** `enable` with a new token, or a scope change,
  reaches a worker at its next image pull. A withdrawn login stays in the Orchard worker's
  environment, as the fallback, until it restarts (`sudo launchctl kickstart -k
  system/com.grove.orchard-worker`, or a reboot). `grove doctor` on the Mac reports the
  source of its login (control plane, legacy file, none).
- Not covered: sealed (`network: isolated`) pools pull inside their own VM (`internal/sandbox`) and
  take no registry login yet.
- Troubleshooting: `pull access denied` or `unauthorized` in a job's failure reason means the VM
  has no login for that image (check `grove registry pull status` repos against the pool's
  `runnerImage`/`environments.allow`, then wait one tick), or the token lost `read:packages` or
  access to the package. A `runnerImage` with no registry host (`grove-runner:v1`) is read by
  docker as `docker.io/library/…`; `grove serve` logs a warning for it.

## Where grove listens

grove is only ever reachable over the tailnet. `grove serve` binds `server.listen` from
config.yaml (default `127.0.0.1:6120`) and refuses to start if that address is a wildcard
(`0.0.0.0:6120`, `:6120`) or resolves to anything but loopback or a Tailscale address
(100.64.0.0/10, fd7a:115c:a1e0::/48). `grove doctor` checks the same thing (`grove-listen`). Don't
put grove behind Tailscale Funnel or a public reverse proxy.

```bash
grove config set server.listen 100.x.y.z:6120   # this machine's tailnet IP
```

A server with no operator token, device store or Tailscale auth configured answers every
`/api/v1` request with 503 rather than running open.

The listener (and the local socket) drops a connection that hasn't sent its request headers
within 30 seconds and closes keep-alive connections idle for 2 minutes. There is deliberately no
overall read or write deadline: following a job's logs is one response that stays open as long
as the job runs. Request bodies are capped per route instead: 1 MiB for `POST /jobs` (far above
the 16 KiB Nomad allows a dispatch payload, so a real job never meets it), 64 KiB for
`PUT /jobs/{id}/credentials`, 16 KiB or less for everything else (4 KiB for a join request). A
larger body gets a 400.

## The credential broker

A job never holds a real credential. It gets a placeholder (`gph1_…`), and each worker Mac runs
`grove broker`, the proxy its job VMs send traffic through (port 3128 on the VM bridge address,
192.168.64.1 unless vmnet is configured otherwise). For a request to one of the fixed upstreams
(github.com, api.github.com, api.anthropic.com, api.openai.com, chatgpt.com, Google's coding-agent
API for `agy` (aicode.googleapis.com, cloudcode-pa.googleapis.com, daily-cloudcode-pa.googleapis.com),
and for deploy jobs ghcr.io, app.terraform.io, api.render.com and api.cloudflare.com) the broker:

- terminates TLS with its own CA (`<grove config dir>/broker/broker-ca.pem`), which is
  name-constrained to those hosts, so it can't be used to impersonate any other site. A CA kept
  from a grove that served other hosts is replaced when the broker starts (`LoadOrCreateCA`):
  a VM fetches the CA once, at boot, so one booted before the change trusts only the old one and
  can't clone or call any of those hosts. The broker tells the control plane on every sync when
  it made its CA, and `grove serve` rebuilds each shared VM that booted before then as soon as it
  runs no job (`fleet.BrokerCAs`; the delete reason says "trusts the credential broker's previous
  CA"). Nobody recycles VMs by hand after an upgrade;
- refuses the request unless the placeholder is live, issued for that service, and sent from the
  job's own VM (see "Binding a placeholder to its VM" below);
- swaps the placeholder for the real token in `Authorization` (Bearer, token or Basic, which is
  how git sends it) or `x-api-key`, never anywhere else;
- masks that token in the response headers and body (as is, URL- or JSON-escaped, base64), and
  refuses an upstream reply in an encoding it can't read through.

Any other HTTPS is a plain tunnel and plain HTTP is relayed, both to public IPv4 addresses only:
the tailnet, the LAN, the host and every other private or special range are refused, and so are the
Mac's own addresses and the networks its interfaces are on, whatever range they fall in. IPv6 is
never dialed: the Mac's own global IPv6 address counts as public, and the broker connects from the
Mac, so it would reach every service the Mac listens on. A host with only IPv6 addresses is
refused with a message saying so.

Entries live in memory only, on the control plane and on each broker. An update hands them to the
new version, in memory too; any other control-plane restart forgets every token, and running jobs get them back when their submitter sends them again
(`PUT /api/v1/jobs/{id}/credentials`). The broker pulls its worker's list every 30 seconds from
`GET /api/v1/broker/entries`, with a device credential whose only scope is `broker` and whose name
is the worker's; no other credential, operator's included, can read that route. That credential
is issued only by join approval and is bound to the machine that joined (see "Who can hold a
broker credential" below). An entry leaves when its job ends (the control plane
stops listing it), when its 10-minute lease runs out without renewal, or when the broker restarts.
At most 1,000 entries are held per worker.

### The clone credential only clones

The token armed with `grove github enable` is whatever the operator holds, often a `gh` login that
can write every repository they own. Its placeholder is narrower than the token: the broker swaps
it in only for git's read-only fetch of the job's own repository on github.com
(`GET …/info/refs?service=git-upload-pack`, `POST …/git-upload-pack`, and a Git LFS batch that
downloads). A push, the REST or GraphQL API, or another repository gets a 403
(`placeholder is only for cloning its job's repository`) and nothing is sent.

This covers the credential grove arms. A `github` credential a submitter attaches to a job
(`credentials` in the job request) is not narrowed: the job can do with it whatever GitHub lets
that token do. Give jobs a token scoped to what they need, never a login that can push to the
repository grove updates itself from.

### Binding a placeholder to its VM

The control plane names the VM a job runs in (from the job's placement) but can't know that VM's
address, which exists only on the worker's vmnet bridge. So the broker finds it itself, on every
sync, before it installs anything:

- it runs `tart list --format json` and, for a VM it hasn't resolved yet, `tart ip <vm>`, through
  the worker's own Tart: the Grove Tart shim, `~/.config/grove/tart-bin/tart`, by absolute path,
  the one the worker daemon puts first on its PATH. Never Homebrew's `tart`. The broker runs as
  the same account as the worker, so it sees the worker's VMs;
- the VM it looks for is the running local Tart VM that Orchard named after the job's VM
  (`orchard-<name>-<uid>-<restart count>`);
- an address is kept for 30 seconds, and asked for again at once when the VM restarts (Orchard
  gives it another restart count or uid), so a sync normally costs one `tart list`;
- each entry is installed bound to that address, and a request carrying its placeholder from any
  other address gets a 403 (`placeholder not valid from this address`).

An entry the broker can't bind is **left out**, never installed for any address: no VM named (the
control plane hasn't placed the job, or the job runs outside a VM), no running Tart VM by that name
on this Mac, no address yet (a VM that is still booting), two running VMs under one name, two VMs
resolving to one address, or no Grove Tart on this Mac. Its placeholder then gets a 403
(`unknown or expired placeholder`), and the broker tries again on its next sync and whenever a job
sends a placeholder it doesn't know (at most every two seconds). `broker.err.log` says once per VM
why, with the VM and job ids and never a token or placeholder:

```
broker: left out the entries of a VM with no address to bind them to; its jobs' placeholders are refused until it resolves vm=… jobs=[…] reason="…"
```

So a job whose first request races its VM's DHCP lease can see one 403, and a worker whose Grove
Tart is missing or broken (`grove doctor`, `grove install --role worker`) serves no credentials at
all. `/healthz` counts only bound entries. Nothing about this is stored: addresses, like entries,
live in the broker's memory.

Entries come from job submissions: a job's `credentials` (docs/JOBS.md) become placeholders in
its env and entries in the control plane's memory, and a broker is served only the entries of live
jobs placed on its worker. They leave the control plane when the job ends or is canceled. Sealed
pools take no credentials, since their VMs block the host and so the broker.

`grove setup` installs the broker on every worker. When the control plane approves the Mac, it
hands out the broker credential along with the others; setup keeps it in a 0600 file,
`~/.config/grove/credentials/broker`, owned by the worker account (no Keychain: the broker starts
at boot, before anyone logs in), and stages the `com.grove.broker` LaunchDaemon, which the
`worker-daemons` step of the privileged checklist installs into `/Library/LaunchDaemons` with
`UserName` set to the worker account and loads. It runs `grove broker --server <control plane>`
and logs to `~/Library/Logs/grove/broker.log` and `broker.err.log`. The control plane's own worker never joins Orchard that way, so when no broker credential is stored `grove install --role worker` there joins for the broker credential alone (a `brokerOnly` join request it approves itself with the operator token it holds: no Orchard account, no dispatch credential), bound to the address that host reaches its own `grove serve` from. If it says the running `grove serve` predates broker-only joins, restart the server (it is still the old binary) and run the install again. A worker set up by an earlier
grove has the credential in Keychain (service `com.gm2211.grove.broker`, account `broker`); the
broker still falls back to that item, and re-running the install copies it into the file. Running
`grove setup --rejoin` replaces the credential, revokes the old one and restarts the broker. A Mac set up against a control plane
from before the broker gets a warning and a broker with no credential: it still serves its CA and
plain tunnels, every sync fails, and jobs there can't use credentials until `grove setup --rejoin` runs.

`grove doctor` on a worker has a `worker-daemon` row (the Orchard worker's LaunchDaemon is the one
grove renders, loaded in the system domain, with no leftover LaunchAgent) and a `broker` row:
whether the LaunchDaemon is installed and loaded, whether the credential file exists, is 0600 and
is the user's, and, once a VM has created the bridge, whether the broker answers and its last sync
with the control plane worked, with its entry count.

Not wired in yet: shared VMs don't trust the CA or use the proxy. That lands separately.

### Who can hold a broker credential

`GET /api/v1/broker/entries` returns real tokens (and, once, a queued keychain password), so the
credential that reads it is kept narrower than the operator token:

- **Only join approval issues it.** `POST /api/v1/access/devices` and `grove access issue` refuse
  the `broker` scope (403), whatever credential asks. A worker gets its broker credential from
  `grove setup` plus `grove join approve`; the control plane's own worker from `grove install
  --role worker` there.
- **It is bound to the machine that joined.** Approval records, on the credential in
  `devices.json` (`boundIp`, `boundNode`), the tailnet address the join request came from (the
  request is refused unless that address is the connection's own source) and, when the control
  plane has the `tailscale` CLI, the stable id of the Tailscale node at that address.
  `/broker/entries` then answers only that machine: the same node (over its IPv4 or IPv6 tailnet
  address) when Tailscale can name the caller, otherwise only the recorded address. Anything
  else gets a 403 and a `broker: refusing a broker credential presented from a machine it is not
  bound to` line in the server log. A bound credential is also refused on the local socket,
  which has no peer address. If `tailscale whois` fails for a moment the recorded address alone
  decides. `grove access list` shows each broker credential's binding.
- **A worker's name can't be taken over quietly.** A join request that uses the name of a worker
  that already exists (Orchard lists it, online or not, or a live broker credential carries the
  name), from a machine that worker's broker credential is not bound to, is not approved by a
  plain `grove join approve CODE` or the Approve button: the answer is a 409 that names the
  address (and Tailscale node name) asking, `GET /api/v1/join/pending` marks the request
  `replacesWorker`, and the panel shows the command instead of the button. If it really is that
  Mac (its tailnet address changed, or it is a replacement machine with the same host name),
  check the address and run `grove join approve CODE --replace`. When Orchard can't be listed
  the approval is refused the same way (502) unless `--replace` is given.
- **Nor from the worker's own address while it runs.** A request from the address a worker's
  credential is bound to says which machine asks, not who on it: the worker's user, another
  user's process on that Mac, or a VM behind its address on a host with no firewall. So while
  that worker's broker has polled in the last 5 minutes, such a request is refused the same way
  (409, `replaceReason: "live-worker"` in `GET /api/v1/join/pending`, the command instead of the
  button). If you ran `grove setup` on that working Mac yourself just now, approve it with
  `--replace`. A Mac whose worker has been stopped for 5 minutes, or that is new, re-joins with
  a plain approval. The poll times are in memory, so for the first 30 seconds after `grove
  serve` restarts a running worker is not yet known to be running.

**After upgrading from a grove without bindings.** Existing broker credentials have no binding.
They keep working from any address, and the server logs once per credential, per start:
`broker: this worker's broker credential is not bound to its machine`. `grove access list` marks
them `NOT bound to a machine`. To bind one, run `grove setup --rejoin` (or `grove setup --user <user>
--rejoin`) on that Mac again and approve it with `grove join approve CODE --replace`; the
override is needed that one time because an unbound credential can't show the request comes from
the same Mac, so read the address in the refusal before you give it. Once the worker is back
online the old credential is revoked, including a broker-only credential that was minted with
`grove access issue --scope broker` when that was still allowed. For the control plane's own
worker: `grove access revoke` its old broker credential, delete `~/.config/grove/credentials/broker`
and run `grove install --role worker` there again. Until a worker is re-joined, its unbound
credential still gets its jobs' entries, so the worker keeps running, but never the keychain unlock
(the panel's "Unlock keychain" answers 409 for that worker) or the registry login for VM images
(the worker falls back to its own `credentials/registry` file). It is a plain bearer token: revoke it (`grove access revoke DEVICE_ID`) if it may have
leaked.

A machine may hold at most 5 join requests waiting for approval (256 in total); more get a 429
until one is approved or expires (10 minutes).

## Credentials for orchestrators and scripts

An orchestrator (an agent runner, a CI script) should not hold the operator token: it can approve devices,
recycle VMs and arm private-repo sourcing. Mint it its own revocable, scoped credential instead:

```bash
# on any machine with the operator credential; the raw token is printed to stdout once
grove access issue --name ci-bot --scope read --scope dispatch > ci-bot.token
grove access list                       # shows the new device id and its scopes
grove access revoke DEVICE_ID           # when it's no longer needed
```

Scopes: `read` (fleet, and the jobs this credential submitted — status, logs, artifacts),
`dispatch` (build + agent jobs), `dispatch:build`, `dispatch:agent`, `dispatch:shell` (raw `shell`
jobs; never implied by `dispatch`), `worker:snooze:<worker>` (snooze and wake that one worker and
nothing else; see "Snoozing your own Mac"), `emergency:cutoff` (pull the kill switch and read its
state, nothing else; see "Emergency cutoff"), `operator` (everything). A non-operator credential only ever
sees and cancels its own jobs, and job `env` values come back `[redacted]` to everyone. The same
thing over HTTP is `POST /api/v1/access/devices` with `{"name": ..., "scopes": [...]}`. The
`broker` scope is the one scope neither issues: see "Who can hold a broker credential".

`--expires-in 180d` (or any Go duration, `"expiresIn": "4320h"` over HTTP) makes a credential stop
working after that long. `grove access list` shows the date, and its holder sees it in
`GET /api/v1/whoami` (`expiresAt`), so it can ask for a new one in time.

### Argos on the control-plane Mac: the local socket

When the orchestrator runs on the control-plane Mac itself (Argos on the Studio), it shouldn't
use Tailscale identity: that Mac is usually also a worker, and its job VMs reach the network
through its address. Give it the local socket instead, and an expiring token on top:

```bash
grove config set server.socket /Users/Shared/grove/api.sock
grove config set server.socketUsers giulio      # the macOS user Argos runs as
# restart grove serve, then:
grove access issue --name argos --scope read --scope dispatch --expires-in 180d
```

`grove serve` then also listens on that socket. Requests on it never touch the network, so
nothing on the tailnet and no job VM can reach them. Only the listed users can connect: grove
checks the user the kernel reports for each connection, not the socket's file mode, and closes
anyone else's connection unread. Every request on the socket still needs a bearer token, and
Tailscale identity counts for nothing there. So if Argos ever moves off this Mac, it carries
its token with it and is never left with no authentication.

Re-running `grove setup` on a Mac gives it a new credential. Once that Mac is back online, grove
revokes the Mac's earlier setup credentials (same name, read/dispatch scopes only), so
`grove access list` holds one live credential per Mac. Credentials issued with `grove access issue`
are never revoked this way. Stale ones left from before this change go with the Mac's next
`grove setup`, or `grove access revoke DEVICE_ID` by hand.

## Tailscale identity instead of tokens

A machine on the tailnet can call the API with no grove token at all: `grove serve` looks up who
the caller is with `tailscale whois` on the connection's peer address (the address WireGuard
already authenticated) and gives it the scopes you granted that identity. Nothing is minted,
stored or rotated, and removing a node from the tailnet (or a tag from a node) removes its access
within 30 seconds. Grant scopes in the tailnet policy file, next to the rest of your ACLs:

```jsonc
"grants": [
  {
    "src": ["tag:argos"],
    "dst": ["tag:grove"],          // the control plane's tag
    "ip":  ["tcp:6120"],
    "app": {"github.com/gm2211/grove": [{"scopes": ["read", "dispatch"]}]}
  }
]
```

or, without touching the policy file, in the control plane's `credentials/server`:

```yaml
server:
  tailscale:
    grants:
      - match: tag:argos              # a node tag
        scopes: [read, dispatch]
```

Grant tags, not user logins. An untagged machine is identified by its owner's login, and a grant
to a login covers every machine that person owns. That includes worker Macs, whose shared-pool
jobs reach the control plane through the Mac's own network and so arrive with the Mac's identity.
For that reason grove refuses Tailscale identity auth from any Orchard worker's Mac (matched by its
MagicDNS name) whatever it is granted; a worker uses the device credential `grove setup` stored
in its Keychain. `server.tailscale.trustWorkerHosts: true` turns that check off, and with it lets
every job on a shared pool act with its host's scopes.

The scopes are the same as for device credentials (below); unknown ones are ignored. Both sources
add up. A peer that nothing grants gets a 401, as does a bad `Authorization` header from any peer
(a token, when sent, is always the identity). To check what a machine gets, `curl` the
control plane's `/api/v1/whoami` from it: a Tailscale principal's id is `tailscale:<node stable
id>`, with the node's tags. It needs the `tailscale` CLI on the
control plane, is on whenever one is found, and `server.tailscale.disabled: true` turns it off.
Requests that reach grove through a local proxy (`tailscale serve`, nginx) come from loopback and
are never authenticated this way.

Bearer tokens keep working alongside it, so moving an orchestrator over is: grant its tag, stop
sending the token, then `grove access revoke` its device credential.

## Named secrets for jobs

A job that needs a credential (a Claude or Codex sign-in, an API key) names it instead of carrying
it: `"secrets": ["CLAUDE_CODE_OAUTH_TOKEN"]`. The value lives on the control plane
(`secrets.json` next to `config.yaml`, mode 0600) and is exported into the job under that name at
dispatch; the submitter never sends or sees it, and job history keeps only the name.

The value travels in the job's Nomad dispatch payload, which only the task that needs it receives,
never in dispatch meta (`env_json`), which every task of the job has in its environment. Inside
the allocation it reaches the caller's script through a file only the job's user can read, deleted
before the script starts (docs/JOBS.md "The dispatch payload"). Two things follow: a job's script
and the secrets it names must fit Nomad's 16 KiB payload together (the job is refused with a clear
error otherwise), and anything that can read Nomad's job API can still read a payload while the
job exists, so keep Nomad's ACLs on. Upgrading from a grove that sent secrets in `env_json` needs
only the control plane upgraded and `grove serve` restarted; before going back to an older grove,
let jobs that name secrets finish.

The job itself does hold the real value, so prefer a per-job credential for anything the broker can
swap (see "The credential broker" above): there the job holds only a placeholder. Argos sends its
own Claude sign-in that way, so a fleet it dispatches to needs no `CLAUDE_CODE_OAUTH_TOKEN` secret
here. Named secrets stay the way for the rest: Codex's `auth.json`, which its CLI parses instead of
sending as a header, and any value whose service the broker does not know.

```bash
# on any machine with the operator credential; the value comes from stdin or an env var, never argv
# (only for a dispatcher that does not send its Claude sign-in as a credential)
claude setup-token | grove secret set CLAUDE_CODE_OAUTH_TOKEN --allow tag:argos
grove secret set CODEX_AUTH_JSON --allow tag:argos < ~/.codex/auth.json
grove secret set OPENAI_API_KEY --from-env OPENAI_API_KEY --allow DEVICE_ID
grove secret list                         # names, grants, fingerprints, last use — never values
grove secret rm OPENAI_API_KEY
```

`--allow` takes a Tailscale tag (`tag:argos`), a Tailscale identity (`tailscale:<stable id>`) or a
device credential id, and repeats; with none, only an operator can request the secret. Running
`grove secret set` again rotates the value (the next dispatch gets it) and replaces the grants.
Names are shell variable names; `PATH`, `HOME` and the like, and the `NOMAD_`/`GROVE_` prefixes,
are refused. Values may be multi-line (up to 64 KiB). The same operations are
`GET /api/v1/secrets` and `PUT`/`DELETE /api/v1/secrets/{name}`.

## Native toolchains on macOS

A job's environment may name a rust, node or python toolchain (exact versions; the control plane
sets the dispatch meta `toolchain_json` and `toolchain_hash`, see nomad/jobs/README.md). A macOS
worker VM installs it natively, once, and every job with the same spec reuses it.

- **Who installs.** The `source` task, after the clone token is gone, runs the root-owned
  `/usr/local/libexec/grove-toolchain` as `_grovetool` (UID/GID 7462, no shell, home `/var/empty`),
  never in the job's checkout and never as root or the job user. It re-validates the spec with `jq`
  and recomputes the hash (a mismatch is refused), writes the only `mise.toml` mise sees (`[tools]`
  only), and runs the VM's pinned `mise` with `HOME=/var/empty`, no global config,
  `MISE_PYTHON_COMPILE=0` (prebuilt Python), and `RUSTUP_HOME`/`CARGO_HOME`/`MISE_DATA_DIR`/
  `MISE_CACHE_DIR` inside the entry, under a 20-minute watchdog. mise's rust support drives rustup,
  which mise fetches (`rustup-init`) when the entry has none; the installer then sets the version as
  rustup's default. `_grovetool` is in the pf anchor beside the job users: it reaches the public
  internet (which the downloads need), not home networks, and not SSH.
- **Where.** `/private/var/grove-toolchains/mise-<mise version>-<spec hash>/`, owned by
  `_grovetool`, mode 0755: jobs can run it, not write it. A finished entry has `.complete`, a
  `paths` file (`mise bin-paths`, each line inside the entry) and `.lastuse`; an installer in
  progress holds `.lock-mise-<...>` (a lock older than 30 minutes is taken over; a waiting install
  of the same spec reuses the other's result). The cache lives on the VM's disk: a recycled VM
  starts empty, and the first job with a spec pays the download; a new mise version in the image
  makes new entries.
- **Eviction.** After each install or hit, entries unused for 24 hours are removed, oldest first,
  until at most three remain; an entry a job is using is never removed. `run.sh` marks use with a
  file `<entry>.<alloc id>` in the sticky `/private/var/grove-toolchains/.use` directory (removed
  when the job ends, and ignored once 24 hours old).
- **Image rollout.** The mise binary is baked by `images/macos-worker` at a pinned release with a
  checked SHA-256 (`mise_version`/`mise_sha256` in the template). To change it, bump both together
  and roll the image as above. The `_grovetool` user, cache directory and installer come from the
  fleet startup script, so they appear on any VM created or restarted by a new grove, with no new
  image; the installer needs the image's mise, and a job whose environment names a toolchain on an
  older image fails with exit 70 and "mise: not found" in its log.
- **Debugging.** The installer's output (mise, rustup) is in the job's log, since `run.sh` replays
  the source step's. On the VM: `ls -la /private/var/grove-toolchains`, and a failed entry is
  deleted, so rerun the job.

## Letting jobs clone private repos (and turning it back off)

Grove has no GitHub credential until you give it one, so a job against a private repository fails
at `git clone` with `Repository not found`. Arm one only for as long as you need it:

```bash
# on any machine with the operator credential
export GH_TOKEN=github_pat_…                       # or: grove github enable --token-stdin < token.txt
grove github enable --repo gm2211/grove --allow tag:argos --ttl 4h   # --repo is required
grove github status
grove github disable                               # wipes the token from the control plane
```
Add `--renew gh` (with `--ttl 720h`, say) to stop it lapsing: at half its lifetime `grove serve`
replaces the token with the one `gh auth token` prints for the user it runs as, keeping the
repositories, the allow list and the TTL. It needs `gh` logged in for that user on the control
plane; if that login is gone the credential lapses at its expiry, and `grove github disable` ends
it at once as before.


Notes worth knowing before you arm it:

- **Who gets it.** Only a job submitted by an operator, or by a principal you named with
  `--allow` (repeatable): a device credential's id (`grove access list`), a Tailscale identity's
  `tailscale:<stable id>`, or a Tailscale tag (`tag:argos`). It is the same syntax as `grove secret
  set --allow`. With no `--allow`, only operators' jobs clone privately. Being able to dispatch is
  not enough: every enrolled worker Mac holds a credential that can dispatch builds, and a worker
  Mac hosts the VM whose source task receives the token, so it can read it. For the same reason
  **never `--allow` a worker Mac's own credential**; name the orchestrator's.
- A job from anyone else is not refused. It is dispatched with no token and fails at `git clone`
  exactly as it would with nothing armed, so a submitter can't tell whether a credential is armed
  or what it covers.
- **Which repos.** Name each with `--repo owner/name` (required, repeatable, `owner/*` allowed).
- **Which token.** Use a **fine-grained personal access token, read-only (`Contents: read`),
  limited to exactly those repositories**, with a short expiry of its own. Not a classic PAT: it
  reaches every repository you can. A GitHub App installation token (minted per job, an hour's
  life, one repository) would be stronger still; grove doesn't mint those yet.
- **It always expires.** `--ttl` defaults to 24h; a longer one must be asked for explicitly and
  the longest is 720h (30 days). When it lapses the stored token is wiped. There is no "armed
  until disabled" any more: re-arm it (a cron job with the token on stdin is fine) or keep the
  window short.
- **Upgrading with a credential already armed** (by grove v0.1.42 or older, which had no allow
  list and allowed no expiry): the first `grove serve` of the new version keeps it working as it
  was, for **any** submitter, for at most 24 hours from that start (sooner if it had its own
  expiry), then wipes it. `grove github status` and the Settings panel show `allowed: ANY
  submitter` and a warning for as long as that lasts, `grove serve` logs a warning at start and
  each time that rule is what gave a job the token, and a restart doesn't extend the deadline.
  Run `grove github enable --repo … --allow … --ttl …` once after upgrading; that ends the
  transitional rule at once. To end it without re-arming, `grove github disable`.
- Use the **`https://`** clone URL. build/agent jobs with any other repo URL are refused.
- The same controls are in the web UI under **Settings -> Private repository sourcing** (operator
  credential only), and `grove github status` shows the fingerprint, scope, expiry and last use.
- Rotating: run `grove github enable` again with the new token; it replaces the armed one.

The full contract — how the token reaches the clone, what is and isn't stored, and who can read it
while a job runs — is in [docs/JOBS.md](JOBS.md#private-repositories).

## Isolating a pool's network

No worker VM joins the tailnet. A shared VM's Nomad client dials the control plane's RPC
address (port 4647 on the host of `nomad.url`, which the control plane resolves to an IP, since
guests resolve names through public resolvers only) through its host Mac's NAT, and the host's
own Tailscale carries it the rest of the way. So the tailnet's ACLs must let each worker Mac reach
the control plane on 4647; nothing needs to allow VMs as tailnet devices any more, and
`tailscale.authKey` is no longer used (`grove config set` refuses it). The startup script turns
the image's Tailscale daemon off. To get a shell in a VM, use `orchard ssh vm <name>` from the
control plane rather than tailnet SSH.

A worker VM shares its host Mac's network through Tart's NAT. Left to that alone, the VM could
reach whatever that Mac reaches: your LAN, services the Mac itself runs, and every device on your
tailnet, through the Mac's own Tailscale login. The worker Mac's own firewall (below) stops the
VM itself from doing so. Its jobs are held back twice: a firewall in the guest
(`grove-egress-fence` in DOCKER-USER for Linux containers, the `com.apple/grove-jobs` pf anchor
for the macOS job user) refuses every private, tailnet and link-local address, with exactly one
exception, TCP to the default gateway the guest got from DHCP on port 3128: the host Mac's
credential broker, which listens only on that address. The gateway is read each time the fence
loads; a guest with no IPv4 default route gets no exception.

At boot a shared VM fetches the broker's CA from `http://<gateway>:3128/ca.pem` and keeps it only
if it is a single CA certificate (pathlen 0) whose critical name constraints permit only the
broker's hosts (github.com, api.github.com, api.anthropic.com, api.openai.com, chatgpt.com,
ghcr.io, app.terraform.io, api.render.com, api.cloudflare.com, aicode.googleapis.com,
cloudcode-pa.googleapis.com, daily-cloudcode-pa.googleapis.com, or
some of them) and exclude every IP address; even a forged CA that passes can vouch for no other
site. A macOS guest also tries to trust that CA system-wide, for SSL only, because Go and Swift
tools there (such as `agy`) verify with the system trust store and ignore `SSL_CERT_FILE`. Current
macOS refuses that without a person or MDM (`AuthorizationRightSet not allowed`, seen on 26.6.2 in
2027-01), so on such a guest those tools can't use a brokered credential: run them on a Linux pool,
where they read `SSL_CERT_FILE`. The VM then
advertises the broker as Nomad node meta (`grove_broker`, `grove_broker_ca`, in
`grove-broker.hcl`), and each build/agent/shell job's `run.sh` sets `HTTPS_PROXY`/`HTTP_PROXY` to
it and `SSL_CERT_FILE`, `CURL_CA_BUNDLE`, `GIT_SSL_CAINFO`, `REQUESTS_CA_BUNDLE` and
`NODE_EXTRA_CA_CERTS` to the system roots plus that CA. Tools that trust only the macOS keychain
won't accept the broker's certificates. With no broker (none answering within two minutes of
boot, or a CA that fails the check, reported in the startup script's output) jobs run without
one, and a job whose environment holds `gph1_` placeholders says so in its log. After installing
the broker on a worker, recycle its VMs so they pick it up.

`network: isolated` seals a pool's VMs instead:

```yaml
pools:
  - name: linux
    network: isolated
  - name: macos
    network: isolated
```

A sealed VM reaches the public internet and nothing at home: not your LAN, not your tailnet, not
its host Mac, and not grove's control plane (Nomad, Orchard, the artifact store, the API). Every
exchange between home and a running job is opened from home.

What changes for that pool's VMs:

- **Softnet, host blocked.** Each VM runs on Softnet instead of Tart's NAT, with
  `--net-softnet-block "out @host"`. The guest reaches public internet addresses only. The host
  can still open connections into the guest, which is how Orchard runs the startup script and how
  grove drives each job. Softnet's rules match addresses, not ports, so there is no hole for the
  host's credential broker: a sealed job gets no broker credentials.
- **No Nomad, no Tailscale, no credentials.** The startup script turns off the image's Nomad client
  and Tailscale (on macOS it disables and boots out their launchd jobs, `com.grove.nomad` and
  `homebrew.mxcl.tailscale`). The VM holds no tailnet key, no Nomad token, no artifact store key
  and no clone token.
- **Public DNS.** The guest resolves through 1.1.1.1 and 8.8.8.8 (Linux: `/etc/resolv.conf`;
  macOS: `networksetup -setdnsservers` on every network service), because the resolver DHCP hands
  out is the blocked host.
- **A fence for job containers** (Linux). `/usr/local/sbin/grove-egress-fence`, run before every
  Docker start and once by the startup script, keeps job containers off private, CGNAT and
  link-local addresses and off the guest itself.

How a sealed pool's job runs. Its Nomad job (`nomad/jobs/sandbox.nomad.hcl`) isn't placed in a VM
but on the control plane, whose sandbox-host Nomad client runs exactly these jobs (node meta
`grove_sandbox_host`; see "Nomad mutual TLS and client introduction"). There `grove sandbox run`:

1. fetches the repository on the control plane, with the armed clone token if there is one, but
   checks out no file there: the checkout happens inside the job's container;
2. takes a free slot in one of the pool's sealed VMs (a Linux VM runs as many jobs at once as fit
   its CPU and memory at the pool's `jobCPU`/`jobMemory`; a macOS VM runs one), skipping VMs that
   are shutting down;
3. through Orchard, creates a fresh container in that VM from the pool's runner image and copies
   in the checkout, the script and the job's environment (minus `GH_TOKEN`/`GIT_TOKEN`, which only
   served the clone);
4. starts it, streams its output into the job's log, and polls it every 15 seconds;
5. when it exits, copies a build's `./artifacts/**` out into the artifact store (a directory on
   the control plane, see "Artifacts" below), then removes the container.

A job whose VM stops answering for a minute is reported **lost**, and its timeout (124) and
cancellation work as for any other job. The job's log names the VM it ran in.

Before you switch a pool over:

1. **Softnet on every worker Mac that runs the pool**, able to become root by itself, because
   Orchard starts it with no terminal to ask for a password. `grove install --role worker
   --softnet` installs it and prints the one-time `softnet-root` command for an admin to run;
   `grove doctor` shows a `softnet` row. Redo that command after any `brew upgrade softnet`,
   which drops the SUID bit (isolated VMs on that Mac fail to start until you do).
2. **The control plane runs sealed jobs.** Re-run `grove install --role control-plane` on the
   control plane after upgrading grove: it sets up and registers the sandbox-host Nomad client
   that runs sealed pools' jobs. `grove doctor` shows a `sandbox-host` row once a pool is
   sealed.

Then set `network: isolated` and let the reconciler recreate the pool's VMs (`grove fleet plan`
shows the change first). Re-running `grove serve` (the control-plane install reloads it)
registers the pool's jobs from the sealed template.

Recycling a sealed VM (`POST /api/v1/vms/{name}/recycle`, TTL, or drift) runs its shutdown
script, which marks the VM so no new job lands in it and waits for the running ones to finish.

Limits:

- The per-job `image` override is ignored (as on every pool).
- A job still reaches anything on the public internet, your home's public IP included.
- (Linux) Job images must already be in the VM image or come from a public registry (the default runner
  image is on ghcr.io): the guest can't pull from a registry on your LAN or tailnet.
- A job can't call home while it runs (the grove API, your orchestrator, anything on your tailnet). Whatever
  it needs goes in with it; whatever it produces comes out as its log, exit code and artifacts.

### The root helper

`com.grove.root-helper` is a root LaunchDaemon, installed once on a worker Mac by an admin's
`sudo grove doctor --fix`, that does the root steps the worker user's grove asks for. A request is a
JSON file in its inbox (owned by the worker user, regular, size-capped, strict JSON); the helper
checks it against a fixed grammar and answers in `status.json` (`grove root-helper status`), by
SHA-256, never echoing a request. Request version 1 is the VM firewall's rules. Version 2 is:

- `daemons`: for `com.grove.orchard-worker` and `com.grove.broker` only, a `program`, `args`, `env`
  and `workingDir` (inside the worker user's home). The helper renders the plist from one fixed
  template: `UserName` is its configured user (never root, never from the request), `KeepAlive` and
  `RunAtLoad` are true, no `GroupName`, and the logs are the helper's own, `/Library/Logs/grove/<user>/<name>.log`,
  in a directory only root can change, each file created by root without following a symlink and
  handed to the user. Env keys are `[A-Z_][A-Z0-9_]*` and never `DYLD_`/`LD_`. It installs the plist
  as root's 0644, `launchctl bootout` (gui and system), waits for the unload, `launchctl bootstrap
  system`. A daemon already installed and loaded as asked is left running (the helper repeats its
  last request every five minutes).
- `retire`: the same two labels: bootout and remove the plist, if it is a regular root-owned file.
- `keepAwake: true`: `pmset -a disablesleep 1`.

The helper never touches files under the user's home: the user's grove removes its own old
LaunchAgent plist once the daemon is loaded (`retire-launchagents`). `grove doctor` shows
`worker-daemon` and `host-firewall` remedies as `grove doctor --fix` (no admin) when the helper reads
version 2, and as the one-time `sudo grove doctor --fix` when it is missing or version 1.

### The worker Mac's own firewall

The guest fences run inside the VM, so a job that gets root in its VM could take them down. The
`com.apple/grove-vm` pf anchor on each worker Mac holds the same line from outside, for every VM
on vmnet's NAT bridges (`bridge100`–`bridge109`), shared or sealed, Softnet or not. A VM reaches
the internet, and of the Mac and its networks only:

- DHCP (UDP 67) and DNS (UDP/TCP 53) on the vmnet gateway,
- the credential broker on the gateway, TCP 3128,
- Nomad RPC, TCP 4647 on the control plane's address only (this Mac itself when the control plane
  runs here), never port 4647 on any other private or tailnet address.

Everything else bound for a private, tailnet, link-local or multicast address, or for any of
the Mac's own addresses, is refused, and so is all IPv6 apart from neighbour discovery. The Mac's
own connections to its VMs (Orchard's SSH, port forwards) still work, because their replies match
the state they opened.

#### A worker with no VM firewall

A shared pool's VMs run only on a Mac whose firewall is loaded. Each worker's broker tells the
control plane, on its ordinary 30-second sync, whether the anchor is live (the root helper's
status, or the `com.grove.pf-vm` LaunchDaemon being installed with a last run that succeeded). A
Mac that says it is missing (a rootless install without `--firewall`, an anchor that failed to
load) gets no new shared VM: the fleet plan reports the pool blocked on that worker and why,
its idle shared VMs are deleted, and one still running a job is left to finish. The pool keeps
running on the other workers. Run `grove doctor --fix` on the Mac; the next sync after the anchor
loads unblocks it, with nothing to do on the control plane.

The check is about the anchor being loaded, not about its rules being this release's (that is
`grove doctor`'s `host-firewall` row), so a release that edits a rule never empties the fleet. A
worker that has not reported yet (a grove older than this check, or the first seconds after the
control plane restarts) is not blocked. Sealed pools are not affected: Softnet fences them.

**Which address is the control plane's.** The control plane hands every VM port 4647 on the host of
its own `nomad.url`, resolved to an IP. A worker is not told that address, so the install takes the
host of, in this order: `nomad.url` in this user's `config.yaml` (the control plane's own Mac, or
an override you add on a worker whose Nomad does not run on the control plane's host), the grove
server URL (`--server`, the join result, or what the installed broker runs with), then the Orchard
controller URL. grove's control-plane install runs all three on one host, so they agree.

- An IP address is used as it is. `localhost`, or a name or address that is this Mac's loopback,
  becomes pf's `self`: Nomad RPC on this Mac's own addresses.
- A name (usually the control plane's MagicDNS name) is resolved when the plan is built, with the
  Mac's own resolver (`dscacheutil -q host -a name <host>`), and every IPv4 address it has goes into
  the rule. The root LaunchDaemon holds addresses and never looks a name up.
- A name that does not resolve **fails** the `host-firewall-stage` step and the `host-firewall`
  doctor check, with the name in the message. grove does not fall back to "any address": that would
  quietly reopen the port on every private network. Bring Tailscale (or DNS) up and run the install
  again; the firewall already installed keeps loading the rules it has.
- If the control plane's address changes, the plist grove renders changes with it: `grove doctor`
  reports `host-firewall` as "not the one this grove renders" and the next `grove setup` (or
  `grove install --role worker`) offers the root step again. Until then VMs on this Mac cannot
  reach Nomad at the new address, so their nodes go down; nothing else is opened.
- The same goes for the first install after upgrading from a grove whose rule allowed port 4647 on
  any address: doctor reports the drift, and the root step replaces the plist.
- If VMs on a worker never register after this change, compare the pass in
  `sudo pfctl -a com.apple/grove-vm -s rules` with the server address in a VM's
  `/etc/nomad.d/grove-rpc.hcl` (macOS guests: `/usr/local/etc/nomad.d/grove-rpc.hcl`). They differ
  only when Nomad is not on the host the worker knows the control plane by; put that Nomad's HTTP
  URL as `nomad.url` in the worker user's `config.yaml` and run `grove install --role worker` as
  that user (an admin's `grove setup --user` cannot read that file, so it would render a different
  plist and refuse the staged one).

`grove install --role worker` stages the LaunchDaemon `com.grove.pf-vm` in
`~/.config/grove/pf/` and prints the privileged step that installs it, which an admin runs once
per Mac, and again whenever an upgrade or a moved control plane changes the rules (`grove doctor`
says so):

```
sudo install -o root -g wheel -m 0644 ~/.config/grove/pf/com.grove.pf-vm.plist /Library/LaunchDaemons/com.grove.pf-vm.plist \
  && { sudo launchctl bootout system/com.grove.pf-vm 2>/dev/null; sudo launchctl bootstrap system /Library/LaunchDaemons/com.grove.pf-vm.plist; }
```

The LaunchDaemon carries its whole loader, rules included, and runs only `/bin/sh` and
`/sbin/pfctl`, so nothing this user (or Homebrew) can rewrite runs as root. It loads the anchor
at boot and every five minutes, which also refreshes the Mac's own addresses, reloads
`/etc/pf.conf` only if pf has lost its `com.apple/*` hook, and turns pf on if it's off. The
`host-firewall` check in `grove doctor` passes when the installed plist is the one this grove
renders and its last run loaded the anchor. To look at the live rules:
`sudo pfctl -a com.apple/grove-vm -s rules`. To take it out:
`sudo launchctl bootout system/com.grove.pf-vm && sudo pfctl -a com.apple/grove-vm -F all`.

### Sealed macOS pools

A macOS guest has no container runtime, so a sealed macOS pool's jobs run differently in step 3
and after step 5:

- **The job runs as the unprivileged `_grovejob` user** (the same account a shared macOS pool's
  jobs use), in a fresh run directory under `/private/var/grove-job/runs/`, in its own process
  group; never as root and never as the VM's admin login. See docs/JOBS.md "Sealed pools".
- **A fresh VM for every job.** A sealed macOS VM runs one job at a time and only one job ever:
  once the job is over, grove marks the VM draining, deletes it through Orchard, and the fleet
  reconciler recreates it from the image on its next tick (every 30 seconds by default). Nothing a
  job leaves behind (files, processes, a changed system setting) can reach the next job. A VM
  that still holds an earlier job (its `grove sandbox run` was killed before it could clean up)
  is deleted by the next job's runner instead of being used.
- **Boot cost.** Each job waits for its VM to be recreated and boot first, typically a minute or
  two on top of the job itself, and longer for a large image on a busy Mac. A queue of jobs runs
  at the pace VMs come back.
- **Two VMs per Mac.** Apple's licence lets a Mac run at most two macOS VMs at once, and the
  virtualization framework enforces it. A sealed macOS pool's `perWorker` is therefore 1 or 2,
  and counts against the same two VMs as any shared macOS pool on that Mac; jobs per Mac at a time
  equal the pool's `perWorker`.
- **Sizing.** `jobCPU`/`jobMemory` and the runner image don't apply: the job has the whole VM, as
  sized by the pool's `cpu`/`memory`.
- **Timeouts** are kept by the job's own `run.sh` in the VM (macOS has no `timeout(1)`), with the
  control plane as a backstop: a job past its timeout is stopped (TERM, then KILL after 10
  seconds) and reports 124 as usual.
- `hostXcode` works as on a shared macOS pool, per Mac: a VM on a Mac that reports an Xcode gets
  it shared and checked at boot (Nomad stays off); one on a Mac without gets a plain sealed VM.
- There is no in-guest packet fence like Linux's `grove-egress-fence`: Softnet's host block is
  what keeps the guest (and so the job) off home addresses.

## Log locations

| Component | macOS (launchd) | Linux (systemd --user) |
|---|---|---|
| Orchard worker | `~/Library/Logs/grove/orchard-worker.log` (+`.err.log`) | n/a (worker is macOS-only) |
| Orchard controller | `~/Library/Logs/grove/orchard-controller.log` | `journalctl --user -u grove-orchard-controller` |
| Nomad server | `~/Library/Logs/grove/nomad.log` | `journalctl --user -u grove-nomad` |
| grove server | `~/Library/Logs/grove/server.log` | `journalctl --user -u grove-server` |

Job logs themselves (build/agent/shell) come from Nomad — `grove dispatch`'s status/logs
subcommands, or `GET /api/v1/jobs/{id}/logs?follow=1`.

## Disk space: what grove cleans up by itself

Nothing grove leaves on a host grows without bound, and none of it needs a person. `grove serve`
and every worker's broker run a disk guard every 30 minutes (`internal/install/diskguard.go`):

| What | Where | Bound |
|---|---|---|
| launchd logs (never rotated by macOS) | `~/Library/Logs/grove/*.log`, `/Library/Logs/grove/<user>/*.log` | past 64 MiB, cut in place to the last 8 MiB behind a `--- grove trimmed this log ---` line |
| Binaries a self-update replaced | `grove.<version>.bak` beside each grove | the newest 2 stay |
| Tart's image and IPSW cache (worker Macs) | `~/.tart/cache` | entries no clone opened in 7 days are pruned (`tart prune --entries caches --older-than 7`); VMs are never touched |
| Job history (control plane) | `~/.local/state/grove/jobs.json` | finished jobs drop after 30 days, and the oldest beyond 5000 (never within 24 h of their end) |
| Artifacts (control plane) | `artifacts.dir` | per job and per retention as below, and never below 5 GiB free on the volume |
| A VM's own disk (worker Macs) | the Tart VM under `~/.tart/vms` | a shared VM that has grown by `recycleDiskGiB` GB or more since its first reading, taken 15 minutes after it started (40 for a macOS pool, off for Linux unless set in fleet.yaml; negative turns it off), is rebuilt by the fleet reconciler once idle, never under a job; its size alone never rebuilds it, since Tart counts the blocks a clone shares with its image; its broker reports the size on each sync |

`~/.tart` above is the default. To keep a worker Mac's VMs and images on another drive, run on that Mac:

```
grove worker storage /Volumes/Fast/grove-vms   # move there
grove worker storage                           # show the folder and the space left
grove worker storage default                   # back to ~/.tart
```

It snoozes the worker, waits for its jobs (`--wait`, 2 h), switches, restarts the worker, wakes it and
deletes the old folder's cached images, which are pulled again into the new one. VMs grove didn't make
stay where they are and are listed. The drive must be APFS (any other format copies a whole disk image
per VM). The folder is `worker.vmStorage` in config.yaml. While the drive is missing the worker refuses
to start rather than fill the Mac's own disk; `grove doctor`'s `vm-storage` row says so, and the worker
starts by itself once the drive is back. If that row says the worker can't write there though you can,
macOS is refusing a background program: allow it under System Settings > Privacy & Security > Full Disk
Access.

On Linux the units log to the journal, which journald bounds. Nomad bounds its own allocation
directories and task logs (10 × 10 MB of logs per task). A shared VM keeps its newest 50 ended jobs
until its disk is 95% full (`grove-gc.hcl`): at Nomad's own 80%, which an image can pass by itself, a
job's log was gone seconds after it ended. An ended job leaves only its `./artifacts` and its log: its
checkout, build output and temp files are deleted. `grove logs` says so when a log is gone. The control
plane's own Nomad client, which runs sealed and private jobs, keeps its newest 50 finished jobs' logs
whatever the disk use: at 80% Nomad would delete a log the moment its job ended, before anyone could
read it. `grove serve` moves an older install to that by itself. A
VM's disk is bounded by its size and goes with the VM. `grove doctor`'s `tart-disk-free` row says
how much room a worker Mac has left.

## Upgrading

- **grove CLI**: re-run `scripts/install.sh` (or `brew upgrade grove` on macOS), then re-run
  `grove install --role <role>` to pick up any new config/unit templates — it's idempotent, so
  already-correct steps are skipped.
- **`grove serve` keeps running the binary it started with.** `grove install --role
  control-plane` restarts it; replacing the file alone changes nothing until the service restarts
  (macOS: `launchctl kickstart -k gui/$(id -u)/com.grove.server`; Linux: `systemctl --user
  restart grove-server`). Its
  `grove serve: listening` log line names the version it runs, and so does `GET /healthz`.
- **Orchard** (the control plane's controller and every worker) is built from source at
  `OrchardForkCommit` (`internal/install/download.go`), fetched by SHA, never from the tip of
  gm2211/orchard's main. Each build records its commit: the worker bundle in
  `Contents/Resources/grove-orchard-commit`, the controller's binary in `orchard.grove-commit`
  beside it. When the pin moves, `grove install --role control-plane` / `--role worker` rebuilds
  and restarts the controller / worker. To move it, merge to the fork, then bump the
  constant here in a reviewed PR.
- **Orchard / Nomad**: `grove install` re-checks each binary; bump the version pin (and
  every per-platform SHA-256 beside it, in `internal/install/download.go`) in this
  repo's install steps and re-run to pick up the change (Homebrew formulae upgrade in place;
  Linux downloads re-fetch the pinned version).
- **`brew upgrade tart` on a worker**: the worker runs Tart from its own copy
  (`~/Applications/Grove Tart.app`), made from the Homebrew version at install time. After the
  upgrade, re-run `grove install --role worker` to re-make the copy (and restart the worker);
  `grove doctor`'s `headless-tart` check fails until you do.
- **A Homebrew upgrade adds the third-party-tap trust gate**: `brew update && brew upgrade` on a Mac
  that already has `tart`/`nomad` installed can pick up a Homebrew version that now refuses
  to load formulae from an untrusted tap (`Error: Refusing to load formula … from untrusted tap …`)
  even though nothing about grove's own config changed. Re-running `grove install --role <role>`
  fixes it — it re-trusts `openai/tools`/`cirruslabs/cli`/`hashicorp/tap` as needed
  before touching anything that installs from them — or run `grove doctor` first to see exactly
  which tap it is and the `brew trust <tap>` command to run by hand.
- **Restart a supervised service** after a config change: macOS control plane —
  `launchctl kickstart -k gui/$(id -u)/com.grove.<name>`; macOS worker (its Orchard worker and
  broker are system LaunchDaemons) — `sudo launchctl kickstart -k system/com.grove.<name>`, or,
  without sudo, as the worker user, `kill -TERM` the `pid` that
  `launchctl print system/com.grove.<name>` shows (KeepAlive starts it again); Linux —
  `systemctl --user restart grove-<name>`.

## Artifacts

Build artifacts live in a plain directory on the control plane: `artifacts.dir` in `config.yaml`,
`~/.local/state/grove/artifacts` unless you changed it, laid out as `jobs/<job id>/<path>`
(directories 0700, files 0600). Nothing else serves or holds them: `grove serve` lists them,
streams them through `GET /api/v1/jobs/{id}/artifacts/{path}` and deletes them once their
retention runs out (docs/JOBS.md "Artifact retention"); `grove sandbox run` writes the ones it
copies out of sealed VMs. Only sealed pools' builds produce artifacts today.

- **Disk use**: at most 2 GiB per job, gone 15 min / 1 h after the job ends, and an upload that
  would leave less than 5 GiB free on the volume is refused. `du -sh
  ~/.local/state/grove/artifacts` shows what's there now.
- **Moving it**: stop `grove serve`, move the directory, `grove config set artifacts.dir <new>`,
  start `grove serve` again. Jobs running at that moment lose their artifacts.
- **Upgrading from MinIO**: re-run `grove install --role control-plane`. It stops and removes the
  old `com.grove.minio` / `grove-minio` service and drops the S3 keys from `config.yaml`. Then
  delete what MinIO left behind yourself: `rm -rf ~/.config/grove/minio` (its data, root
  credential and policy file), plus `~/.local/bin/minio` and `~/.local/bin/grove-mc` on Linux, or
  `brew uninstall minio/stable/minio && brew untap minio/stable` on macOS. Artifacts stored in
  MinIO are not migrated; they were due to expire within the hour anyway.

## Re-checking health

`grove doctor` any time — it's read-only, 3s-timeout HTTP checks, and never hangs.

## Restarting the Orchard controller onto the rendered unit

`grove install --role control-plane` renders the controller's LaunchAgent (or systemd unit) with
the flags grove's config expects: `orchard controller run --listen <tailnet-ip>:6120
--insecure-no-tls`, plus `--insecure-allow-host-dirs` only when `fleet.yaml` has a pool with
`hostXcode` or `privateModels`, and
`--host-dir-policies=/Users/Shared/grove-models:ro` only for `privateModels`. Orchard reads no environment variable for any of that (only `PORT`, and
`ORCHARD_HOME` for its data), and launchd/systemd never source
`~/.config/grove/orchard-controller/env`. An older grove rendered the unit with bare
`controller run`, so a controller restarted from that unit listens on `:6120` on every interface
with auto-generated TLS and no host-dirs: every worker and grove (all plain `http://<ip>:6120`)
then fails to connect, and Xcode host mounts are refused. A launchd job also keeps the arguments
and environment of the plist it was bootstrapped from, so re-rendering the file changes nothing
until the job is reloaded. `grove doctor` (`orchard-controller-unit`) and `grove install` report a
running controller that differs from the rendered unit; install never restarts it.

On macOS, `grove serve` does the steps below by itself (`install.HealOrchardController`, checked
every 30 minutes, or every minute while a job keeps it from acting). It waits for a moment with no
pending or running job; after half an hour without one it acts while shared-pool jobs run, since those
go through Nomad, but never while a sealed or private pool's job does. It rewrites a plist that
differs from the rendered one, reloads a controller that runs other flags or holds
`ORCHARD_BOOTSTRAP_ADMIN_TOKEN`, waits up to two minutes for the controller to answer, and
otherwise puts back a plist with the arguments that were running (never the token) and reloads
that. It reloads at most once a day and logs what it did. Deleting the `bootstrap-admin` service
account (next section) stays a hand step: it needs that account's own admin credential.
The manual steps, for Linux or when the log says it could not:

Restart onto the rendered unit (control plane, as the user that owns the controller):

1. Re-render: `grove install --role control-plane` (or `--dry-run` first). Check the plist:
   `plutil -p ~/Library/LaunchAgents/com.grove.orchard-controller.plist` must show `--listen`,
   `--insecure-no-tls` and no `ORCHARD_BOOTSTRAP_ADMIN_TOKEN` (Linux: `systemctl --user cat
   grove-orchard-controller.service`).
2. Pick a quiet moment. Workers reconnect on their own; running VMs and jobs keep running, but
   scheduling pauses while the controller is down (seconds). Note `orchard list workers` and
   `orchard list vms` for comparison.
3. Reload the job (macOS): `launchctl bootout gui/$(id -u)/com.grove.orchard-controller`, then
   `launchctl bootstrap gui/$(id -u) ~/Library/LaunchAgents/com.grove.orchard-controller.plist`
   (Linux: `systemctl --user daemon-reload && systemctl --user restart grove-orchard-controller`).
   An account with no screen session has its agents in `user/$(id -u)` instead of `gui/$(id -u)`:
   use the one where `launchctl print <domain>/com.grove.orchard-controller` answers.
   Use bootout/bootstrap, not `kickstart`: only a reload picks up the new arguments and drops the
   old environment.
4. Verify: `grove doctor` shows `orchard-controller`, `orchard-controller-unit` and
   `orchard-controller-credential` passing, `orchard list workers` shows every worker back
   within a minute or two, and `tail ~/Library/Logs/grove/orchard-controller.err.log` has no TLS
   or bind errors. If a worker does not return, its Orchard URL is wrong, not the controller's:
   compare it with `orchard.url` in `config.yaml`.
5. Roll back (the plist is the only thing that changed): restore the previous plist and repeat
   step 3. Never paste a token into the plist to do so.

## Deleting the bootstrap admin service account

If a controller was ever started with `ORCHARD_BOOTSTRAP_ADMIN_TOKEN` set (by a hand-edited plist,
`launchctl setenv`, or a shell), Orchard created a `bootstrap-admin` service account holding
**every** role (`admin:write`, `worker:issue`, `host-process:*`, `compute:*`) with that token, and
re-creates it with the same token on every start while the variable is set. Grove never sets the
variable and never needs that account: grove's own account is `grove` (`compute:read`,
`compute:write`, `compute:connect`, token in `config.yaml`), plus the narrow issuer account.
`grove doctor` (`orchard-controller-credential`) fails while the running controller's environment
holds the variable. Treat the token as compromised if it was ever typed, logged or shared.

Order matters: the account comes back on every start while the variable is set, so first remove
the variable, restart, and only then delete.

1. Remove the variable from every place it lives: the controller's plist
   `EnvironmentVariables`, `launchctl getenv ORCHARD_BOOTSTRAP_ADMIN_TOKEN` (clear with
   `launchctl unsetenv ORCHARD_BOOTSTRAP_ADMIN_TOKEN`), shell profiles, 1Password/Keychain notes
   you do not need.
2. Restart onto the rendered unit (previous section). Without the variable and with other
   service accounts present, Orchard leaves `bootstrap-admin` alone instead of re-creating it.
3. Confirm grove works without it. From the control plane: `grove doctor`, and
   `ORCHARD_URL=http://<ip>:6120 ORCHARD_SERVICE_ACCOUNT_NAME=grove ORCHARD_SERVICE_ACCOUNT_TOKEN=...
   orchard list workers` (put the token in the environment from `config.yaml`, never on the
   command line).
4. Identify the account. You need an admin credential for the next commands, and the only admin
   is the one you are deleting, so use the `bootstrap-context` Orchard saved under
   `$ORCHARD_HOME` (`orchard context list`; `orchard context default bootstrap-context`):
   ```
   orchard list service-accounts
   ```
   The one named `bootstrap-admin` with all eight roles is the target. Do not touch `grove`, the
   issuer account or any other. Check `config.yaml` (`orchard.token`, `server.*`) and `orchard get
   service-account grove` to be sure none of them is the one you are about to delete.
5. Delete it: `orchard delete service-account bootstrap-admin`. Then drop the saved context that
   holds its token: `orchard context delete bootstrap-context`. Grove's `grove` account is
   untouched, so `grove serve`, dispatch and the fleet reconciler keep working, and workers keep
   their own connections.
6. Verify: `orchard list service-accounts` (as `grove`, which lacks `admin:read`, it will be
   refused: that is expected, use the admin context if you kept one) and `grove doctor` all
   passing.

What you lose: nothing in grove needs `admin:write` at run time, but creating a service account or
worker-issuer later (for example `grove install` on a rebuilt control plane, which creates `grove`
through the bootstrap context) needs an admin. The supported way to get one is a fresh control
plane install (empty database: Orchard bootstraps a random-token `bootstrap-admin`). On a
running one, create a named admin account first (`orchard create service-account ops-admin
--roles admin:read --roles admin:write --roles worker:issue`, token to a 0600 file or the
Keychain, never the controller's environment) before deleting `bootstrap-admin`, and delete that
one when you are done.

## Troubleshooting

**`not joined: <worker>: 2 running VMs … with no ready Nomad node for 39h`** in `grove status`
or `grove doctor` (`vms-joined`). An online worker's VMs run but never register with Nomad (more
than 5 minutes), so they take no job. The line names the Mac, its VMs, how long, the last Nomad
error when grove knows one (e.g. `dial tcp 100.101.229.60:4647: i/o timeout`: the VM can't reach
the control plane's Nomad RPC) and the worker's grove version, then the fix to run on that Mac as
its worker user. A grove that reports a version (0.1.76 or newer) fixes itself with
`grove doctor --fix`. One too old to report a version can't be updated from here: run
`brew upgrade gm2211/grove/grove && grove install --role worker` on it once. Where the
version isn't known (`grove doctor` or `grove status` can't reach the grove API) the line says
so and offers both.

`grove doctor --fix` on that Mac repairs it (`vms-joined` is an automatic fix now), one printed
line per step: it checks the broker is up, that GET `/nomad-relay` on the VM bridge answers
`grove-nomad-relay/1` (restarting the broker once if not, and naming the grove version if it still
doesn't), that this Mac can itself open a TCP connection to the control plane's Nomad RPC address
(if not, the relay can't help and it says so), and then waits for a fresh report from the control
plane. If VMs are still outside Nomad it asks the control plane, through the broker's next poll,
to rebuild them: once each, only while idle, at most one request per Mac per 10 minutes. It then
waits up to 10 minutes for every VM to be a ready Nomad node and fails naming the VMs otherwise.
The relay covers Linux and macOS guests; the control plane sets it up inside the VM, at enrolment.
`grove worker verify [--timeout 20m]` runs the same wait (and the same repair, once) and exits
non-zero when VMs are still not nodes at the timeout; `grove setup` runs it at the end.

**A test job on each VM.** Being a Nomad node does not prove a VM runs a job, so once every VM is a
node, `grove worker verify`, `grove setup` and `grove doctor --fix` (after its repair) ask the control
plane, through the broker's poll (`Grove-Worker-Request: probe=<id>`), for a test job on each VM of
that Mac. The control plane runs its own fixed job (`nomad/jobs/probe.nomad.hcl`: `echo` in the pool's
runner image on Linux; `/bin/echo`, or `xcodebuild -version` in a `hostXcode` pool, as `_grovejob`
on macOS) pinned to that VM's node, waits up to 2 minutes per VM, and always purges it. The request
names nothing: the control plane picks the VMs from Orchard's running ones on that worker, skipping
sealed and GPU pools. A VM already running a job passes without one. Each Mac gets one run at a time
and one per 10 minutes (30 seconds after a run that failed). The probe job is never in `grove jobs`;
the result per VM is in `~/.config/grove/not-joined.json` under `probe`. A control plane older than
this feature never answers, and verify says so; `--no-test-job` skips the test.

The control plane also runs this test by itself, on every worker that should have VMs: five minutes
after the worker reports a new grove version, and every 6 hours. A failed test is repeated every 10
minutes. After 30 minutes of failures the worker is a `job-check-failed` problem in `GET /fleet`,
with the reason, until a test passes. Offline, paused and snoozed workers are left alone.

**Can the control plane `tailscale ssh` to this Mac?** `grove worker verify`, `grove setup` and
`grove doctor --fix` also ask the control plane (`Grove-Worker-Request: ssh=<id>`, the same poll, no
new route) to run `tailscale ssh <account>@<this Mac's tailnet address> -o BatchMode=yes -o
ForwardAgent=no -o ClearAllForwardings=yes true`, after the Nomad part and whatever it found. The
address is the one this Mac's broker credential was bound to when you approved its join, and the
account is the one its broker reports (letters, digits, `_ . -`, never `root`); neither comes from the
request. The control plane waits 15 seconds, runs one at a time and one per minute per Mac (15
seconds after a failed one) and keeps the result in memory for an hour; the Mac that runs the control
plane is skipped (`self`). Results: `ok`; `check` (the tailnet's SSH rule is in check mode, so SSH works
once a person approves; grove never logs or shows the approval link); `policy` (add the account to
`users` in the `ssh` rule that lets the control plane reach this Mac; grove never edits the policy);
`no-account`; `off` (`sudo grove doctor --fix` turns the SSH server on); `failed`. A failure makes
the command exit non-zero but doesn't change or repair anything about Nomad. The answer is in
`~/.config/grove/not-joined.json` under `ssh`; a control plane older than this never answers and the
Mac only warns after 45 seconds. On the control plane, `grove doctor` shows `workers-ssh`, the latest
result per online worker (also the `ssh` line of each worker in `GET /api/v1/fleet`); "not checked
yet" is fine. On a worker Mac the `tailscale-ssh` row fails for Tailscale's macOS app and for SSH off.

`grove doctor` on the worker Mac itself reports it too (`vms-joined`): the control plane hands each
worker's broker its own not-joined VMs on the broker's poll, and the broker writes them, with the
time of the report, to `~/.config/grove/not-joined.json` (names, times and Nomad's error, no
credential). Doctor reads that file; a report older than 10 minutes is flagged as stale, and an
empty one means this Mac's VMs have joined.

**Tart flashes in the Dock on a worker Mac.** Something ran Homebrew's `tart` instead of the
Grove Tart copy (which is a background app). Confirm with
`/usr/bin/log show --last 2h --style compact --predicate 'process == "launchservicesd" AND eventMessage CONTAINS "cirruslabs.tart"'`:
entries for `com.github.cirruslabs.tart` mean the foreground app was launched; the copy is
`com.gm2211.grove.tart`. Run `grove doctor` (`headless-tart` check), then re-run
`grove install --role worker`, which re-makes the copy and re-renders the wrapper that puts it
first on `PATH`.

**Jobs pending with `DimensionExhausted cpu`** (or `resources exhausted (cpu=1)` on a node with
nothing running). On an arm64 Linux VM the cause is a zero fingerprint (`cpu.totalcompute=0`: no MHz
in `/proc/cpuinfo`); the startup script now writes `cpu_total_compute = nproc * 2000` there, so
recycle the VM to pick it up. On macOS: Nomad's stock CPU fingerprinter badly
under-reports on Apple Silicon (a real M5 Max worker fingerprinted `cpu.totalcompute=24`), which
fails placement for any job whose `resources.cpu` request is a realistic MHz value — every
build/agent/shell job on that node stays `pending` forever. `internal/fleet/scripts.go`'s
startup script is supposed to fix this automatically by computing `cpu_total_compute` from the
guest's actual core count (`ncpu * 2000` MHz) and writing it into the dynamic `grove-meta.hcl` (see
docs/IMAGES.md's two-file config contract) — if you're hitting this anyway:

1. Run `grove doctor` — it warns (`macos-cpu-fingerprint`) when any `macos`-class Nomad node
   reports a fingerprinted CPU under 1000 MHz, or any node reports 0.
2. On the affected Mac, check `/usr/local/etc/nomad.d/grove-meta.hcl` for a `cpu_total_compute`
   line inside its `client {}` block. Missing entirely usually means the startup script hasn't run
   since this fix shipped — recycle the VM (`grove` fleet reconciler recreates it, re-running the
   startup script) rather than editing the file by hand.
3. Present but the Nomad client hasn't picked it up — a `grove-meta.hcl` edit only takes effect on
   the next Nomad client restart: `sudo launchctl kickstart -k system/com.grove.nomad`, then
   `nomad node status -self -verbose | grep cpu.totalcompute` to confirm.
4. Per-job sizing (`JobRequest.Resources` / fleet.yaml's `pools[].jobCPU`/`jobMemory`) is unrelated
   to this — see docs/JOBS.md "Per-job resource sizing" — a request rejected there is a 400 with an
   explicit "exceeds pool's job default" message, not a silently-pending job.

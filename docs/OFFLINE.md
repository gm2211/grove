# Running untrusted jobs offline

Every build, agent and shell command requires a fresh, isolated Linux or macOS VM.
Assume any dependency can read the checkout and environment, control the result, and
write arbitrary logs and artifacts. Keep signing, publishing, deployment, and release
credentials in a separate trusted process. Never run returned binaries on a worker
or control plane as a verification step.

## Upgrade order

1. Pause submissions and drain existing jobs. Inventory outstanding legacy Nomad dispatches.
   Installing a new Grove binary does not revoke existing allocations or remove old Nomad jobs.
   Limit direct Nomad and Orchard access to trusted administrators and Grove services.
2. Prepare trusted base images before updating the pool. Use reviewed immutable image
   references. The Linux [image build](../images/linux-worker/linux-worker.pkr.hcl)
   preloads the default runner by digest. A custom runner must be preloaded under the
   exact reference in the pool. Bake dependencies into the runner or vendor them in
   source. The macOS [image build](../images/macos-worker/macos-worker.pkr.hcl) uses
   RPC without clipboard support. Include Xcode in the guest when needed. Keep
   credentials, user data and previous build state out of both images.
3. Upgrade the control plane and worker binaries together. Rerender the Orchard
   controller, Nomad and worker services with the matching installer. The controller
   must have no host-directory permission. Nomad requires HTTPS, an ACL token,
   mutual TLS client and node credentials, and the dedicated sandbox-host client.
   Restrict the sandbox-host role to trusted control-plane machines. The control
   plane needs Git with `http.curloptResolve`, DNS and direct HTTPS access to GitHub.
   Only GitHub HTTPS repositories are accepted. Fetching follows no redirects.
4. On every worker, use the managed Tart shim, the host firewall and Softnet 0.22.0
   or newer with administrator-approved unattended startup. Review any privileged
   installer changes. Run `grove doctor` and `grove sandbox check-worker` as the
   worker account. Fix failures before enabling scheduling. The worker must advertise
   `grove-offline=v1` automatically. Never supply this label manually. A rootless
   worker missing a prerequisite has no offline capacity.
5. Configure fixed-size pools, then start the updated server and reconcile the fleet.
   Grove automatically migrates byte-for-byte matches of either earlier starter
   fleet to one Linux VM and one macOS VM per eligible worker. This increases idle
   memory use compared with scaling from zero. Edited files are never rewritten.
   Missing or empty `network` selects `isolated`. Explicit `shared` entries are ineligible
   for dispatch. Remove elastic sizing, GPU settings, `hostXcode`, custom job
   environments and live toolchain downloads from job pools. A minimal example follows.
   Replace both image references with your own reviewed versions.

```yaml
pools:
  - name: linux
    image: registry.example.com/grove/linux:offline-v1
    network: isolated
    perWorker: 1
    cpu: 4
    memory: 8192
  - name: macos
    image: registry.example.com/grove/macos:offline-v1
    network: isolated
    perWorker: 1
    cpu: 4
    memory: 8192
```

The server refuses invalid configuration or failed template registration. It uses
`grove-sealed-v1-<kind>-<pool>`. A queued runner rereads the fleet and checks its
OS, image, slot count and resources before preparing the job. If no offline pool
exists, Grove refuses new work. If no eligible VM becomes available, the job
can time out. Never fall back to a shared template.

## What to verify

- Confirm only the intended upgraded workers are eligible. Check for one new
  Orchard VM UID per attempt and replacement after success, error, cancellation,
  worker restart and runner interruption. A durable controller claim and a root-owned
  guest marker prevent reuse. Keep the controller state directory persistent.
- Confirm the observed VM runs headless with clipboard, audio and nested virtualization
  disabled, no directories or bridged network, no network allows, and both
  `out @host` and `out 0.0.0.0/0`. The managed launcher validates the actual Tart flags
  and removes the dynamic Softnet policy channel. The host firewall loader record
  is a prerequisite. It cannot establish the current packet-filter state by itself.
- Before transferring source, Grove checks the guest's live firewall configuration.
  Linux additionally needs Docker running with Nomad and Tailscale stopped.
  Job containers have no external network, no capabilities and no new privileges.
  macOS uses a dedicated unprivileged account and PF blocks on job sockets and
  off-VM egress. The guest agent remains a trusted management channel.
- Use a disposable acceptance fleet with consented test endpoints. Require independent
  observation of the active host filter and denied guest traffic for the host, a job
  on a different VM, private networks, and IPv4 and IPv6 tailnet fixtures. Establish
  a positive control for each endpoint from a trusted test client. Repeat after
  restarts. A missing listener, failed DNS lookup or missing job is inconclusive.
- Keep secrets out of scripts and environment variables. Only non-sensitive input
  belongs in the checkout. Grove rejects named secrets and broker credentials, but
  arbitrary values supplied by callers are visible to dependencies. Job outputs can
  carry private data or malicious content even with all networking disabled.

## Repeatable checks

```sh
go test ./...
go test -race ./internal/dispatch ./internal/sandbox -run 'TestDefensivePolicy5000Cases|TestRunnerOfflinePolicyMatrix|Readiness'
GROVE_OFFLINE_DOCKER_TEST=1 go test -count=1 -v ./internal/sandbox -run '^TestDockerOfflineRuntime$'
```

The policy matrices use fake Nomad and Orchard clients. The opt-in Docker test uses
the local Unix socket, imports a temporary static fixture, checks two concurrent
containers with the production launch flags, and removes them and the image.
It checks network namespace separation and route selection without sending
datagrams. Neither suite establishes hypervisor safety or live fleet isolation.

Upgrade the Orchard controller to the commit pinned by Grove before starting
runners. Every exec and delete requires the VM UID observed at admission or
planning time. Orchard checks the UID inside the delete transaction and binds
exec, including session reattachment, to that incarnation. Grove's worker wrapper
requires the guest-agent transport so the worker dials the UID-specific Tart VM.
A stale UID or an older controller fails the operation. There is no retry by name.
Legacy Orchard routes remain available to trusted administrators and older clients.
Drain those clients before upgrading. This guarantee assumes unique, immutable
controller-issued UIDs, trusted workers and the managed transport.
If verification fails, keep submissions paused while restoring known-good isolated
images and matching services.

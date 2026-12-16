# Cloud nodes

> **Offline execution policy**
> Cloud pools remain available for inventory and draining. Grove refuses new jobs on
> these machines because they lack disposable offline VMs. The setup and dispatch
> instructions below describe the legacy cloud-node architecture.

A cloud node is a Linux machine you rent (Hetzner, AWS, anywhere with SSH) that runs jobs for
grove while grove trusts it with nothing. It never joins your tailnet, nothing on it can open a
connection toward your machines, and its jobs never see a secret, a credential or your private-repo
token.

```
 your control plane (home)                         cloud node (rented)
 ┌───────────────────────────┐   SSH, dialled OUT   ┌────────────────────────────────┐
 │ grove serve               │ ───────────────────▶ │ sshd: user grove, key only,    │
 │  cloudnode.Manager        │                      │  forced `grove cloud-node apply`│
 │   1. push identity (stdin)│ ═══ session ═══════▶ │  writes Nomad TLS + intro token│
 │   2. ask: listen on       │                      │  aliases <cp-ip> on lo         │
 │      <cp-ip>:4647         │ ◀══ remote forward ═ │ Nomad client ─▶ <cp-ip>:4647   │
 │   3. first byte 0x04?     │                      │   (lands in sshd, comes home)  │
 │      splice to Nomad RPC  │                      │ jobs: docker, egress-fenced    │
 └───────────────────────────┘                      └────────────────────────────────┘
```

## How it stays zero trust

- **Egress only.** The control plane connects out to the node over SSH and keeps that connection
  open. Your router, firewall and tailnet admit nothing new. The node's Nomad client reaches the
  control plane only inside that connection: its sshd listens on the control plane's Nomad RPC
  address, which the node keeps as an alias on its loopback, and hands each connection back over
  the tunnel.
- **Only Nomad RPC comes home.** The control plane passes a tunnelled connection on only when its
  first byte is Nomad's RPC-over-TLS byte (0x04), and only to its own Nomad RPC address. Nomad's
  mutual TLS runs end to end through it, so the node authenticates with a one-day certificate bound
  to its name and an introduction token bound to its cloud pool's node pool. Nothing else (no
  HTTP, no broker, no Orchard, no tailnet) is reachable through it.
- **Pinned.** A node is added with its SSH host key's SHA-256 fingerprint, read from the node's own
  console. The control plane talks to nothing else at that address.
- **The node's account can do one thing.** `grove cloud-node setup` makes a `grove` account with no
  password, a root-owned home and `authorized_keys`, no TTY, no agent or X11 forwarding, no local
  forwarding, remote forwards of port 4647 only, and a forced command. sudo lets it run exactly
  `/usr/local/bin/grove cloud-node apply`, which reads the identity from stdin (never argv).
- **Nothing to steal.** A cloud pool is `Untrusted` in dispatch:
  - a job runs there only when it names the pool. No placement or fallback ever moves a job there,
    and a cloud pool's jobs move nowhere else;
  - `credentials` (broker placeholders) are refused at submit;
  - named `secrets` are refused at submit;
  - no private-repo token is handed out, so only public repositories clone;
  - the job record says `untrusted: true`.
- **Fenced jobs.** Job containers sit behind the Linux VMs' egress fence. They reach the public
  internet only: no private, CGNAT or link-local address, so not the cloud's metadata service, and
  nothing on the host, the loopback alias included.
- **Cutoff.** The emergency cutoff closes every tunnel, marks every cloud node severed and drains
  its Nomad node. A severed node comes back only through `grove cloud add` again.

What is *not* protected: anything the job itself sends or computes. The cloud provider and anyone
who controls the machine can read and change the job's code, inputs and outputs. Use a cloud pool
for work whose inputs you would publish anyway.

## Setting one up

1. Add a cloud pool to fleet.yaml:

   ```yaml
   pools:
     - name: cloud
       cloud: {}
       # optional, as for any Linux pool:
       # runnerImage: <digest-pinned image>
       # environments: {allow: ["docker.io/library/"]}
   ```

   A cloud pool has no image, VM sizes, `workerSelector`, `fallback`, `network`, GPU or macOS
   settings: `grove serve` refuses them.

2. On the control plane, print its key:

   ```
   grove cloud key
   ```

3. On the rented machine (Ubuntu or Debian, as root), install grove at `/usr/local/bin/grove`
   (root-owned) and run:

   ```
   grove cloud-node setup --authorized-key '<the line from step 2>'
   ```

   It installs Docker, OpenSSH, Nomad (pinned by SHA-256), the egress fence, the `grove` account,
   sshd and sudoers drop-ins, and prints the host key's fingerprint.

4. Back on the control plane:

   ```
   grove cloud add hetzner-1 --pool cloud --address 203.0.113.7 --host-key SHA256:...
   grove cloud list
   ```

   `grove serve` connects within 30 seconds and the node registers in Nomad within a minute.

5. Submit to it by name: `grove dispatch --pool cloud -- <script>` (a job with no pool never lands there).

`grove cloud remove <name>` closes the tunnel and the roll call drains the node.

## Limits (v1)

- The node's sshd must be reachable from the control plane. Restrict it to your home address with
  the provider's firewall if you can.
- No credentials or secrets on cloud nodes. A broker that holds placeholders on the control plane's
  side of the tunnel is the planned way to let a cloud job call an API without the node seeing the
  token.
- Private images can't be pulled: registry logins go only to grove's own VMs.
- `grove cloud-node apply` does not self-update. After a grove release that changes it, install the
  new binary on the node.

# GPU jobs

grove schedules GPU work (training, inference) as a job shape: workers say which GPU they have,
a job says what it needs, and the control plane picks where it runs. Nothing names a machine.

```
job: gpu {backend, minMemoryGiB, prefer}  ──►  control plane ranks the GPU offers  ──►  GPU pool
                                                (GET /compute shows the same list)
```

## What a worker advertises

| Machine | How | Labels / meta |
|---|---|---|
| Apple silicon Mac (worker) | the worker wrapper reads `sysctl hw.memsize`, `machdep.cpu.brand_string` and the GPU core count from `ioreg` at every start | Orchard worker labels `gpu=metal`, `gpu-memory-mib` (the whole unified memory), `gpu-model` (e.g. `apple-m5-max`), `gpu-cores` |
| GPU node (Windows/WSL2 or Linux, NVIDIA) | `grove gpu-node run` reads `nvidia-smi` every 30 s and sends it on its broker poll (`Grove-Gpu` header) | backend `cuda`, model, dedicated memory, compute capability, count, once per kind of card; the control plane re-derives every field (`server.ParseGPUReport`) |

(`internal/compute` holds the label names and the parser; a label that doesn't parse is dropped,
never guessed.)

## GPU pools

A pool with `gpu:` is a GPU pool. Its VMs run only on workers that advertise that backend
(`gpu` is added to its worker selector), and only jobs that ask for a GPU are placed in it
automatically, so a burst of CI never sits on the GPU.

**Apple GPU (`metal`).** A macOS guest reaches its Mac's GPU through Virtualization.framework's
paravirtualized Metal device, so the metal pool is a second macOS pool with a big VM. Elastic
`0..1` keeps that memory free until a GPU job waits:

```yaml
pools:
  - name: metal
    os: macos                  # a second macOS pool (the pool named macos is macOS by default)
    image: ghcr.io/gm2211/grove-macos-worker:latest
    gpu: {backend: metal}
    minPerWorker: 0
    maxPerWorker: 1            # one GPU VM per Mac, made while GPU jobs wait, removed when idle
    cpu: 8
    memory: 98304              # MiB; 96 GiB of a 128 GiB Mac
    jobCPU: 12000              # of the 16000 MHz Nomad counts for 8 cores
    jobMemory: 90112           # one job at a time per VM
    toolchains: {enabled: true}  # so a job can ask for python (MLX) by environment.toolchain
```

The VM counts toward Apple's limit of two macOS guests per Mac; autoscale swaps an idle VM of
another elastic pool for it when needed. A Mac with less memory than `memory` never runs the pool
and its GPU is not offered.

**What runs well in the VM (measured, M1 Ultra host, stock macOS VM vs bare metal):**

| Workload | Stock VM | Bare metal |
|---|---|---|
| MLX-LM, Llama-3.2-3B 4-bit (prompt / generation tok/s) | 1,657 / 172 | about the same |
| llama.cpp, TinyLlama 1.1B Q4_K_M | 432 / 12.6 | 4,872 / 287 |
| llama.cpp, Gemma 12B Q4_0 | 71.7 / 3.4 | 518 / 52.4 |

Source: [cua.ai, "GPU passthrough for macOS VMs"](https://cua.ai/blog/gpu-passthrough-macos-vms).
The guest's paravirtualized GPU reports Apple GPU family 5 with no SIMD-group matrix or bfloat16,
which MLX tolerates and llama.cpp's Metal kernels don't. So: MLX in the metal pool runs at full
speed; llama.cpp and PyTorch MPS run, but slowly. Running jobs on the Mac itself, outside a VM,
would give full speed to everything at the cost of sharing the Mac's kernel with the job; grove
doesn't do that.

**Usable memory.** On Apple silicon the GPU shares the machine's memory. macOS lets the GPU wire
about three quarters of RAM by default, so a metal offer's `usableMemoryMiB` is 3/4 of the pool
VM's memory (capped at the Mac's). `minMemoryGiB` is checked against that number.

**NVIDIA GPU (`cuda`).** A cuda pool is a pool of GPU nodes, not of VMs: no image, no sizes, no
`perWorker`. Each approved GPU node runs its own Nomad client in that pool's node pool, and each
job gets one whole GPU (`device "nvidia/gpu"`) and the `nvidia` Docker runtime.

A node with different cards offers each with its own memory. A job with `minMemoryGiB` runs only on
a card that has it: grove dispatches it to a variant of the pool's Nomad job
(`grove-<kind>-<pool>-gpu<MiB>`, registered at submit) that constrains the device's memory.

On Linux the NVIDIA runtime shows a job only its own card. WSL2 has no per-card devices: every card
comes through `/dev/dxg`, so `nvidia-smi` there lists them all. grove sets `CUDA_VISIBLE_DEVICES` to
the assigned card's id, so CUDA programs see that card alone as device 0. This keeps jobs from
sharing a card by accident; it is not a security boundary, since a script can set the variable
itself.

In fleet.yaml:

```yaml
pools:
  - name: cuda
    gpu: {backend: cuda}
    jobCPU: 8000
    jobMemory: 24576
    environments:               # optional: digest-pinned CUDA images a job may pick
      allow: [ghcr.io/acme/]   # (bash, coreutils and jq, like any environment image)
```

Without an environment a job runs in grove's runner image (Ubuntu with python3 and pip); the
NVIDIA runtime adds the driver's `nvidia-smi` and `libcuda` to it, so `pip install torch` and go.
A GPU node gets no registry login, so its images must be public.

## Windows and Linux GPU nodes

```
Windows PC ──────────────────────────────────────────────┐
│  NVIDIA driver (Windows)     Tailscale (Windows)        │
│  WSL2 distro "grove" (mirrored networking, no drives,   │
│  no Windows interop) ── root:                           │
│    grove gpu-node run ── broker poll ──► control plane  │  GPU report in, Nomad identity out
│    nomad client (mTLS, intro token) ──► Nomad servers   │  node pool "cuda"
│    docker + nvidia runtime + DOCKER-USER fence           │
│      └─ job container ── one GPU                         │
└──────────────────────────────────────────────────────────┘
```

**Set up (Windows) from your Mac.** On any Mac on the tailnet:

```
grove setup --remote g-windows [--remote-user <Windows account>]
```

Tailscale SSH has no Windows server, so this uses Windows' own OpenSSH server. If it is off, setup
prints the one line to paste once at the PC (administrator PowerShell: install and start sshd,
reachable from tailnet addresses only) and waits for it. Then it logs in (ssh's own password prompt,
never stored; with a key on the Mac it authorizes the key, so later runs ask nothing), runs the
script below on the PC, waits out the WSL reboot if there is one, and approves the join itself
with your operator token, after checking the request is a GPU node join from that PC's tailnet
address. Without an operator token on the Mac it tells you the code to approve on the Map.

**Set up (Windows) at the PC.** From PowerShell opened as administrator, one line:

```powershell
irm https://raw.githubusercontent.com/gm2211/grove/main/scripts/install-windows.ps1 | iex
```

then press **Approve** on the grove Map (the request says "GPU node"). The script checks the
NVIDIA driver and Tailscale, installs WSL if needed (one reboot; it carries on when you log back
in), imports Ubuntu 24.04 (checked against Canonical's SHA256SUMS) as the distro `grove`, finds
the control plane on the tailnet, and runs `grove gpu-node setup` inside it. That installs Docker,
the NVIDIA container toolkit (its apt key checked by fingerprint), Nomad 2.0.7 and
nomad-device-nvidia 1.1.0 (both by pinned SHA-256), the Linux VMs' egress fence, and two systemd
units, then asks to join. Needs Windows 11 22H2 or later (WSL's mirrored networking, which lets
the distro use the PC's Tailscale) and an NVIDIA driver. On Linux, `grove gpu-node setup --server
http://<control plane>:6130` as root does the same.

**Keeping it running.** A scheduled task starts the distro when you log in and keeps it up. It
stores no password, so after a reboot the node stays offline until you log in. Logging in is the
only way to bring it back that keeps your password out of storage. The script also turns off sleep
on AC power.

**How it joins.** The join request carries `gpuNode: true`. Approval issues a broker-scoped
credential bound to the PC's tailnet address and node, with the role `gpu-node`. Over that
credential's broker poll (`GET /broker/entries`, no new route) the node reports its GPU and, with
`?nomadNode=1`, collects its Nomad identity: grove's CA, a one-day client certificate of its own,
the control plane's Nomad RPC address and, until it has registered, an introduction token bound to
its name and the cuda node pool. It asks again at half-life. The node checks the identity before
writing it (`gpunode.Validate`: plain names, an `ip:4647` server, a key that matches a certificate
that chains to the CA). A GPU node's poll never carries job entries, a keychain password or a
registry login. The roll call keeps one Nomad node per approved name, in the cuda node pool only,
and drains anything else. The emergency cutoff revokes the credential and drains the node.

**What a job can reach.** Jobs are containers (docker is the only driver; raw_exec is off), with
no volumes and no privileged mode, behind the same DOCKER-USER fence as a Linux VM: the internet,
not the LAN, the tailnet or Windows. The distro mounts no Windows drive and can't start Windows
programs. A job holds no broker placeholders on a GPU node (the pool runs no broker): `credentials`
are refused at submit, and private repositories are not cloned there.

**Remove.** Run the line again with `$GroveUninstall = $true;` in front. Then revoke the node's
credential on the Map.

## Asking for a GPU

`JobRequest.gpu`:

| Field | Values | Meaning |
|---|---|---|
| `backend` | `cuda`, `metal`, `any` (or empty) | the GPU programming model the job is written for |
| `minMemoryGiB` | number, 0 = any | least usable GPU memory |
| `prefer` | `fast` (default), `big` | when several fit: a dedicated card before unified memory, then more memory / the most memory |

Leave `pool` empty. Submit ranks the offers of the GPU pools that accept the job: a worker that is
online and unpaused first (a job for an offline Mac waits for it), then by `prefer`, then by name.
Nothing fits → 400 naming the largest GPU of that kind, e.g. `the job needs 200 GiB of GPU memory
and the largest metal GPU is 72 GiB (m5 in pool metal)`. A GPU job stays in its pool (no fallback).
Naming a pool explicitly still works; a GPU job named into a pool without that backend is a 400.

```sh
grove compute                                    # every GPU, its memory, who's online
grove dispatch --gpu metal --gpu-memory 48 -- python train.py
grove dispatch --gpu any --gpu-prefer big -- ./infer.sh
```

```json
POST /api/v1/jobs
{"kind": "shell", "script": "python infer.py", "gpu": {"backend": "metal", "minMemoryGiB": 48, "prefer": "big"}}
```

MCP: `grove_compute` lists the offers; `grove_run` takes `gpu`, `gpu_memory_gib`, `gpu_prefer`.

## `GET /api/v1/compute`

Read scope. Names workers, pools and hardware, never a job.

```json
{
  "offers": [
    {"worker": "m5", "pool": "metal",
     "gpu": {"backend": "metal", "vendor": "apple", "model": "apple-m5-max", "memoryMiB": 131072,
             "unified": true, "cores": 40, "count": 1},
     "usableMemoryMiB": 73728, "online": true, "paused": false}
  ],
  "pools": [{"name": "metal", "backend": "metal", "running": 0, "pending": 0}],
  "fetchedAt": "2026-12-12T23:00:00Z"
}
```

`GET /healthz` lists `gpu` in `features` when the server understands `JobRequest.gpu`.

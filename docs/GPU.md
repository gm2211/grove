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

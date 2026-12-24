# Private jobs: a local model on words that must never leave

A private job runs a program, a local model server, on words only its caller may read (bank
statements, exported email), in an offline VM of its own, and leaves nothing readable behind. Argos
uses it to answer a private chat with a model on one of the operator's Macs without that Mac's own
user, its disk or any network seeing the words.

Code: `internal/privatejob` (frames, keys, admission), `internal/fleet` (`network: offline`).
Proof: `spec/lean/Grove/PrivateJob.lean`, S26 and S27 in `spec/README.md`, requirements in
`openspec/specs/private-jobs/spec.md`.

## The idea in one line

Everything grove keeps or sends is ciphertext under a key that lives only in memory and dies with
the job.

```
 Argos ──(1) seal words under a fresh key K──► sealed frame
   │                                              │
   │ (2) submit: model, ticket, frame, K          │ payload: the frame only
   ▼                                              ▼
 grove serve ── K into privatejob.Keys ──►   Nomad (control plane's disk): ciphertext + bookkeeping
  (memory only)        │ taken once
                       ▼
 grove sandbox run ──(3) Orchard exec, K on stdin──► offline macOS VM, this job only
                                                       guest helper: opens the frame in memory,
                                                       runs the model server in a RAM-only sandbox,
                                                       seals the answer, drops everything else
 job logs ◄──(4) only "gpj1:…" frame lines kept── runner                 │
   │                                                                     ▼
   ▼                                                      VM deleted when the job is over
 Argos reads the frames, opens them with K, then forgets K
```

After step 4 the key exists nowhere: `Keys` handed it over and forgot it, the runner and the VM are
gone, and Argos dropped it. Every stored copy (the payload in Nomad's state, the logs, the guest's
disk if a lost VM kept it) is then noise.

## The rules, one by one

Each rule is a switch in the Lean model. With every switch on, `main_safe` proves that, for every
behaviour of the program in the VM (it prints what it reads, writes it to files, tries to send it
out) and of the fleet (the VM is lost, the job never starts), nothing reaches the network, the
plaintext and the key are only ever in memory, and nothing readable is left at the end. Each
`control_*` theorem turns one switch off and shows a world where that breaks.

| Rule (Lean `Rules`) | What could go wrong without it | Control | Held in the Go code by |
|---|---|---|---|
| `sealedInput` | the words sit in Nomad's state or the job record | `control_sealedInput` | `Admit` refuses script, env, meta, repo and the rest (`admit_ok_iff`, compared with Go on all 131,072 inputs); the caller seals the input |
| `keyInMemory` | the key sits next to the ciphertext it opens | `control_keyInMemory` | the key is never in the payload, meta, record or an API answer (wiring step, below) |
| `takeOnce` | `Keys` still holds the key after the job | `control_takeOnce` | `Keys.Take` zeroes and forgets it (`TestKeysGiveEachKeyOutOnceAndForgetIt`) |
| `keyExpires` | a job that never started leaves its key in memory for good | `control_keyExpires` | `Keys` forgets after `DefaultKeyTTL` (`TestKeysExpireWhatNobodyTook`) |
| `helperOwnsOutput` | what the program prints lands in the guest's stdout file, on the VM's disk | `control_helperOwnsOutput` | the guest helper pipes the program's stdout and stderr and drops them (wiring step) |
| `filterOut` | without the helper's pipe too, it lands in Nomad's logs | `control_filterOut`, `filter_alone_keeps_logs_clear` | `KeepOutput` (`kept_is_frame`, compared with Go on generated and hostile lines) |
| `offline` | a program that phones home reaches the internet | `control_offline` | `network: offline`: Softnet blocks the host and `0.0.0.0/0`, pf keeps the job user on `lo0` (`TestPlan_OfflinePool_BlocksEveryAddress`) |
| `freshVM` | a reused VM keeps what the program left for the next job | `control_freshVM` | `Admit` takes only macOS pools, whose sealed VMs run one job and are deleted (`internal/sandbox` macBackend) |
| `ramOnly` | a program's cache or log stays on a lost VM's disk until its Mac is back | `control_ramOnly` | the guest helper runs the program under a sandbox profile that allows writes only to a RAM disk (wiring step) |

`Admit` also refuses a rerun (`retryLost`): a rerun would need the key a second time, and `Keys`
gives it out once. That is about not failing confusingly, not about privacy, so it is not a switch.

## What the proof assumes

The proof covers where a private job's bytes go inside grove and what is left once it ends. It
stops at these, which are stated here so nobody reads more into a green check:

- **P1. Nobody has root on the operator's Macs** (the control plane and the worker), and nobody
  can read another process's memory. Root can read any process's memory and the raw disk.
- **P2. XChaCha20-Poly1305 is sound:** a frame without its key says nothing but its padded size
  (4 KiB steps) and that it exists.
- **P3. Softnet does what its block list says,** for every packet the guest sends, and passes no
  IPv6. The guest's pf is a second layer that root in the guest could unload.
- **P4. macOS encrypts swap,** the guest's and the worker Mac's, with a key it keeps in memory, and
  Tart never suspends a VM's memory to disk (grove never asks it to).
- **P5. A deleted file is gone** to anyone without root (P1): the VM's disk image, once Orchard
  deletes the VM. Until then it belongs to the worker Mac's user. With `ramOnly` and
  `helperOwnsOutput` it holds only frames and the OS image, so this matters only if those fail.
- **P6. The caller seals the words, puts nothing else private in the request, and forgets the key**
  once it has the answer. For Argos that is its own model (`argos.spec/models/privateSpace.qnt`),
  which also covers the path from Argos to grove serve: only to a machine Tailscale says is the
  operator's, pinned, no proxy, no redirect.
- **P7. Metadata is not secret:** grove sees which model ran, when, for how long, how big each
  message was to 4 KiB, and whether the job succeeded.
- **P8. The model's weights are not secret:** they come from the VM image or a read-only share.

The Lean model is an abstraction of the pipeline: its rules are facts about the Go code that the
table above says how each is held. `admit` and `keepLine` are transcriptions compared with the Go
functions on every (respectively generated) input; the rest are Go tests, not proofs.

## Status

Built (this change): offline pools, the frame format, `Keys`, `Admit`, `KeepOutput`, the Lean
model and its differential tests.

Next, in order:

1. **Wiring.** `JobRequest.Private` (`{model, ticket, input, key}`; the key `json:"-"` on the
   record, put into `Keys` at submit); a fixed script grove writes itself; `grove sandbox run`
   taking the key from `Keys` and pushing it on the exec channel's stdin; the guest helper (grove's
   own binary, pushed into the VM) with its RAM disk, sandbox profile and output pipe; the runner's
   `KeepOutput` filter; `privateModels` in fleet.yaml and its read-only model share.
2. **Argos.** A private chat's turn goes to a grove private job when the operator picks a Grove
   model: seal, submit through `private_space::reach`, read the frames, open, forget the key; and
   `privateSpace.qnt` gains the grove job as a place with its own controls.
3. **Live check** on a worker Mac: a model answers, `tcpdump` on the host bridge sees nothing from
   the guest, and Nomad's state, the logs and the VM's disk hold no plaintext.

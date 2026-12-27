# Private jobs: a local model on words that must never leave

A private job runs a program, a local model server, on words only its caller may read (bank
statements, exported email), in an offline VM of its own, and leaves nothing readable behind. Argos
uses it to answer a private chat with a model on one of the operator's Macs without that Mac's own
user, its disk or any network seeing the words.

Code: `internal/privatejob` (frames, keys, admission, the guest helper), `internal/fleet`
(`network: offline`, `privateModels`), `internal/dispatch/private.go` (submit),
`internal/server/handlers_private.go` (the key route), `internal/sandbox/private.go` (the runner).
Proof: `spec/lean/Grove/PrivateJob.lean`, S26 and S27 in `spec/README.md`, requirements in
`openspec/specs/private-jobs/spec.md`.

## The idea in one line

Everything grove keeps or sends is ciphertext under a key that lives only in memory and dies with
the job.

```
 Argos ──(1) seal words under a fresh key K──► sealed frame
   │                                              │
   │ (2) submit: model, ticket, frame, K          │
   ▼                                              ▼
 grove serve ── K and frame into privatejob.Keys   Nomad (control plane's disk): a fixed payload
  (memory only)        │ taken once, POST /private/take (operator only)    line, model, ticket
                       ▼
 grove sandbox run ──(3) Orchard exec, K on stdin──► offline macOS VM, this job only, RAM disk
                                                       guest helper: opens the frame in memory,
                                                       runs the model server in a RAM-only sandbox,
                                                       seals the answer, drops everything else
 job logs ◄──(4) only "gpj1:…" frame lines kept── runner                 │
   │                                                                     ▼
   ▼                                                      VM deleted when the job is over
 Argos reads the frames, opens them with K, then forgets K
```

After step 4 the key exists nowhere: `Keys` handed it over and forgot it, the runner and the VM are
gone, and Argos dropped it. Every stored copy (the logs, a lost VM's RAM, if its Mac swapped it) is
then noise, and Nomad's state never held even the ciphertext of the words.

## The rules, one by one

Each rule is a switch in the Lean model. With every switch on, `main_safe` proves that, for every
behaviour of the program in the VM (it prints what it reads, writes it to files, tries to send it
out) and of the fleet (the VM is lost, the job never starts), nothing reaches the network, the
plaintext and the key are only ever in memory, and nothing readable is left at the end. Each
`control_*` theorem turns one switch off and shows a world where that breaks.

| Rule (Lean `Rules`) | What could go wrong without it | Control | Held in the Go code by |
|---|---|---|---|
| `sealedInput` | the words sit in Nomad's state or the job record | `control_sealedInput` | `Admit` refuses script, env, meta, repo and the rest (`admit_ok_iff`, compared with Go on all 131,072 inputs); the caller seals the input |
| `keyInMemory` | the key sits next to the ciphertext it opens | `control_keyInMemory` | the key is never in the payload, meta, record or an API answer (`TestSubmitPrivate_KeepsOnlyBookkeeping`); it leaves `Keys` once, to the operator (`TestPrivateTake_OnceToTheOperatorOnly`), and the runner zeroes it after the push (`TestRunPrivate_OnlyFramesLeaveAndNothingTouchesTheDisk`) |
| `takeOnce` | `Keys` still holds the key after the job | `control_takeOnce` | `Keys.Take` zeroes and forgets it (`TestKeysGiveEachKeyOutOnceAndForgetIt`) |
| `keyExpires` | a job that never started leaves its key in memory for good | `control_keyExpires` | `Keys` forgets after `DefaultKeyTTL` (`TestKeysExpireWhatNobodyTook`) |
| `helperOwnsOutput` | what the program prints lands in the guest's stdout file, on the VM's disk | `control_helperOwnsOutput` | the guest helper (`privatejob.Guest`) sends the server's stdout and stderr to /dev/null and prints only frames (`TestGuestPrintsOnlyFramesAndDeletesItsInputs`) |
| `filterOut` | without the helper's pipe too, it lands in Nomad's logs | `control_filterOut`, `filter_alone_keeps_logs_clear` | `KeepOutput` (`kept_is_frame`, compared with Go on generated and hostile lines), applied by the runner to both streams (`internal/sandbox/private.go` `frameFilter`) |
| `offline` | a program that phones home reaches the internet | `control_offline` | `network: offline`: Softnet blocks the host and `0.0.0.0/0`, pf keeps the job user on `lo0` (`TestPlan_OfflinePool_BlocksEveryAddress`) |
| `freshVM` | a reused VM keeps what the program left for the next job | `control_freshVM` | `Admit` takes only macOS pools, whose sealed VMs run one job and are deleted (`internal/sandbox` macBackend) |
| `ramOnly` | a program's cache or log stays on a lost VM's disk until its Mac is back | `control_ramOnly` | the runner puts the job's run and control directories on a RAM disk it mounts for the job, HOME and TMPDIR included, and the helper runs the server under a Seatbelt profile that allows writes only there and no network but loopback (`TestRunPrivate_OnlyFramesLeaveAndNothingTouchesTheDisk`, `TestSandboxProfileDeniesNetworkAndWrites`) |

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
- **P8. The model's weights are not secret:** they come from a read-only share of
  `/Users/Shared/grove-models` on the worker Mac (`privateModels` in fleet.yaml).
- **P9. Whoever holds the operator token is the operator.** `POST /private/take` answers only the
  operator token (the control plane's own runner uses it), once per ticket. Someone else holding
  it could take a waiting job's key before the runner does; the job then fails, visibly, but that
  key and its input are theirs. Argos's own credential (dispatch scope) can't take a key.
- **P10. Seatbelt enforces its profile** (`sandbox-exec`, deprecated by Apple but still in macOS).
  It is a layer under P3 and the RAM disk, not instead of them.

The Lean model is an abstraction of the pipeline: its rules are facts about the Go code that the
table above says how each is held. `admit` and `keepLine` are transcriptions compared with the Go
functions on every (respectively generated) input; the rest are Go tests, not proofs.

## Status

Built: offline pools, the frame format, `Keys` (key and sealed input, in memory), `Admit`,
`KeepOutput`, the Lean model and its differential tests; and the wiring: `JobRequest.Private`
(`{model, ticket, input, key}`, kept on the record as model and ticket only), the operator-only
`POST /private/take`, `grove sandbox run` taking the key and pushing it with the input and grove's
own binary on the exec channel's stdin, the RAM disk, the guest helper `grove private-guest`, the
runner's frame filter, and `privateModels` in fleet.yaml with its read-only share.

Setting up a pool:

```yaml
pools:
  - name: private
    os: macos
    image: ghcr.io/cirruslabs/macos-tahoe-base:latest
    perWorker: 1
    network: offline
    privateModels:
      models: [Qwen3-14B-4bit]          # directories under /Users/Shared/grove-models
      server: mlx/bin/mlx_lm.server     # a self-contained server there, relative to it
```

The pool runs only on a Mac that has something in `/Users/Shared/grove-models`: the worker looks
each time it starts, and when it does it carries the label `private-models=true` and offers a third
VM slot, so the private VM runs beside the shared macOS and Linux ones (Apple's limit of two counts
macOS guests only, so keep the shared macOS pool at one VM there). After adding the
folder to a Mac, run `grove setup` there so its worker restarts and says so.

Orchard shares no host folder unless told to. Grove tells it: with a `privateModels` pool in
fleet.yaml, the controller it runs gets `--insecure-allow-host-dirs` and
`--host-dir-policies=/Users/Shared/grove-models:ro`, which allows that one folder, read-only, and
needs no Orchard admin login. `grove serve` notices the new pool within 30 minutes and reloads the
controller at a quiet moment (docs/OPERATIONS.md "Restarting the Orchard controller onto the
rendered unit"), updating a control plane's own older Orchard first. Until then no private VM is
created and its log says `host directory "grove-models:/Users/Shared/grove-models:ro" is disallowed
by policy`.

The model server must work in the VM, whose virtual GPU takes only older shaders: install MLX's wheels
built for macOS 15 (`macosx_15_0_arm64`). pip picks the ones for the Mac's own release, and those
crash on import in the VM although they work on the Mac. Everything the server prints is dropped, so
the job's exit code is all it says about a failure: 11 the server could not be started, 15 it ended
by itself, 12 it never answered, 13 it refused the request (`internal/privatejob/guest.go`). To see
the reason, run the server by hand in a VM that is deleted afterwards, with a made-up prompt.

The control plane that runs `grove sandbox run` must be an Apple-silicon Mac: the guest helper is
its own grove binary.

Next, in order:

1. **Argos.** A private chat's turn goes to a grove private job when the operator picks a Grove
   model: seal (the plaintext is an OpenAI chat request), submit through `private_space::reach`,
   read the frames from the job's logs, open them (`privatejob.ReadAnswer` is the reference), forget
   the key; and `privateSpace.qnt` gains the grove job as a place with its own controls.
2. **Live check** on a worker Mac: a model answers, `tcpdump` on the host bridge sees nothing from
   the guest, and Nomad's state, the logs and the VM's disk hold no plaintext.

# Safe updates: design

Status: proposed. Stage 1 is built (#296); the rest is not.

## Why

On 2026-12-16 v0.1.107 stopped the whole fleet:

- The control plane replaced a working grove with one that refused its `fleet.yaml`, and launchd
  restarted it into the same error until someone put the old binary back.
- Every worker installed it on its own within hours. Its worker setup put in a `tart` launcher that
  refused every ordinary VM. Nothing went back, because a worker only moves to a newer version.

## What already holds, and stays

- A worker installs only a release that grove's own release workflow built from `main`, checked
  against Sigstore's root embedded in the running grove (`internal/provenance`). The control plane
  holds no key that could forge one.
- The control plane sends workers no code and no URL.

## What changes

**1. A version is tried on this machine's settings first (#296).** A grove that refuses them is not
installed.

**2. Workers go first, one at a time; the control plane goes last.** The control plane keeps a
rollout: the version, the worker that tries it, and who has passed. In the answer a worker's broker
already polls for, it says which version that worker may move to. The order is one worker, then the
others one by one, then the control plane. A failed health check stops the rollout, and no other
machine gets that version. A worker that can't reach the control plane stays where it is.

**3. A health check after each update, and every 6 hours.** A worker passes when it has started a VM
of each of its pools, that VM has joined Nomad, and a short job shaped like an Argos agent session
(network, one broker credential, its output read back) has run there. GPU machines run a short GPU
job. A machine that fails takes no new work and is listed under `problems`, which Argos already
turns into a repair.

**4. A machine goes back by itself.** Before an update it keeps its last good version: the binary
and the setup files that version wrote. When the health check fails, it puts both back. A small
supervisor, separate from the version it watches, does the same for a control plane that fails to
stay up for two minutes, three times in a row.

## Going back must not become an attack

Going back to an old version can bring back a hole that was fixed. So:

- A machine goes back only to its **own** last good version, one step, from its own disk. It checks
  the binary's recorded digest first. The control plane can stop a rollout, but it can't name an
  older version for a machine to run.
- Each release carries a **floor**: the oldest version still safe to run. It is inside the signed
  release. A worker remembers the highest floor it has seen and never goes below it.
- One machine goes back at a time, and at most once for each release. A second failure stops the
  rollout and asks for a person.
- What a job may do is decided from the worker's own files, so a control plane that was taken over
  can't loosen it.
- Every move, up or down, is recorded with its reason and shown in `GET /fleet`.

## One decision for the owner: a key of your own

Today the proof that a release is real is GitHub's signature on the build. Whoever can merge to
`main` can therefore release. A second signature, from a key in the owner's Secure Enclave, would
close that, but every release would then wait for the owner's fingerprint, including the repairs
Argos makes on its own.

Proposed: keep automatic releases on GitHub's signature, and ask for the owner's key only to go
below the floor, or to send more than one machine back at once.

## Order of work

1. Try a version on the live settings (#296).
2. Last good version kept, and the supervisor for the control plane.
3. Health check, and workers going back by themselves.
4. The rollout order.
5. The floor and the recorded digests.
6. Offline jobs from #278, #281 and #283 return, strict by default, with each job declaring the
   network and credentials it needs. They ship only once 1 to 4 run on every machine.

## Tests each stage needs

- A fake new version that refuses the settings, one that crashes at start, and one whose VMs never
  start: each ends on the old version with the rollout stopped.
- The live fleet's pools, and jobs shaped like an Argos agent session and a GPU job, are accepted by
  every release.
- A control plane that names an older version, a changed last-good binary, and a version below the
  floor are each refused.

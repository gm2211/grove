# spec/ — what grove promises, and the checks that hold it to them

Thirty properties of grove, twelve about progress (liveness, L) and eighteen about what may happen
(safety: mostly who can do what, S), each written down in English, stated in the tool that fits it, and checked against
the Go code. `spec/check.sh` runs all of it and fails if any result changes, in either direction:
a property that should hold fails, or a "before" model stops finding the bug it was written for.
CI runs it on every push (the `spec` job).

| Tool | Used for | Where |
|---|---|---|
| **Quint**, checked by **TLC** (exhaustive) | control loops that race: snooze, dispatch, attempts, fleet, enrolment, a job's whole lifecycle | `quint/*.qnt` |
| **Lean 4** | pure decisions over every possible input: route auth, artifact paths, the broker's swap, private jobs | `lean/Grove/*.lean` |
| **CodeQL** taint tracking | where secrets can flow in the Go code | `codeql/*.ql` |
| **Specify** (`gm2211/specify`) | one gate over the properties as OpenSpec requirements: each linked model check, theorem and Go test, forbidden imports between components (AEL), and a lock that makes a weakened link visible | `../openspec/specs/`, `../.ael/`, `../formal/` |
| **Go tests** | pin each model to the real packages, so code and model can't drift apart | `../internal/conformance`, `../internal/server/spec_conformance_test.go`, `../internal/fleet/convergence_test.go` |

The threat model is the security review's: a tailnet device grove doesn't control (**T**), a
malicious or compromised job (**J**), a compromised worker Mac (**W**), a leaked credential
(**C**). Root on the control plane is the control plane, so it is out of scope.

## Liveness

| ID | Property | Tool | Result |
|---|---|---|---|
| L1 | A worker an operator resumed works again once any snooze on it lapses, unless someone pauses it again. | Quint `snooze.qnt` | **Failed before this change** (a resume racing a snooze left the Mac paused with no reason, forever). Holds now. |
| L2 | Once requests stop, Orchard's pause bit matches the recorded reasons: paused iff a reason exists. Holds even when Orchard refuses one resume. | Quint `snooze.qnt` | **Failed before**, three ways: concurrent pause and resume, a phantom "external" pause, and a failed resume after a snooze (the snooze was cleared first). Holds now. |
| L3 | Every job reaches a terminal state. | Quint `dispatch.qnt` | Holds; fails in `dispatchRunForever` (a run that never ends). |
| L4 | A job queued only because its pool's workers are snoozed is never failed for it, and runs once the snooze ends. | Quint `dispatch.qnt` + Go `TestL4_…` | **Failed before**: in the up to 60 s between a snooze's end and the next fleet tick, the reconcile failed the job as "every worker is paused". Holds now. The pending timeout is covered too: `dispatchClockRuns`, where a snooze does not hold the queue clock, loses the job. |
| L5 | A sealed-pool job terminates, given that owners snooze its Macs and VMs drain only finitely often. | Quint `attempts.qnt` | Holds; fails in `attemptsNoBudget` (a fresh attempt record on every rerun). |
| L6 | From any fleet, one Plan + Apply converges: the next Plan is empty, and stays empty. Every VM left runs on an online, unpaused worker its pool's selector matches and that can get the pool's image. | Go property test, 500 random fleets | Holds. |
| L7 | A VM reaching its TTL is drained before Orchard recycles it (no job lands on a dying VM), is replaced early enough that the TTL cuts off no job, and the pool gets a replacement. | Quint `fleet.qnt` | **Failed before** for jobs longer than the 2-minute drain lead (`fleetTTLOnly`). The drain before the TTL holds while DrainNode fails on fewer than 4 ticks in a row; the 4-failure instance shows the bound is tight. No job is cut off given it is no longer than the replacement lead less the failed tries; the drain's 2 h deadline bounds a job's length. |
| L8 | A running VM's Nomad certificate is renewed before it expires. | Quint `enrol.qnt` | Holds through any outage under 11 h; the 11 h instance shows the bound is tight. |
| L9 | A genuine new VM, or a restarted one, eventually joins Nomad, even when a node of its name lingers, eligible but disconnected, or draining. | Quint `enrol.qnt` | **Failed before this change**: such a node counted as the VM being registered, so a restarted VM got no introduction token and was refused by strict introduction until someone deleted it (`joinBefore`). Holds now, given the VM's Nomad client keeps retrying (strong fairness). |
| L10 | A failed or boot-looping VM, or a not-joined VM its worker asked to rebuild, is rebuilt (once, only while idle). | Quint `fleet.qnt` | Holds. With Plan's rebuild switched off (`fleetNoRebuild`) it fails, so the property is not vacuous. |
| L11 | Every shared-pool job ends, however often its VMs and Macs go away. | Quint `reschedule.qnt` + Go `TestReschedule_BudgetEndsItLostAfterMaxAttempts` | Holds; fails in `rescheduleNoBudget` (no attempt budget: a job lost on every run never ends). |
| L12 | Every submit settles: an accepted job ends, a refused one leaves nothing in Nomad that could run, and once it has ended no copy of it is left queued or running. Holds with everything that touches the job at once: the reconcile sweep, API reads, a Cancel, losses and returns of its machine, a full fleet, and a Nomad that fails a Dispatch it committed. | Quint `lifecycle.qnt` | **Failed before this change**: a Cancel that read the record before a lost job's rerun stopped the old copy and recorded the job canceled, while the rerun stayed queued in Nomad for good, to run unwatched whenever a node freed up (`lifecycleBefore`). Holds now, given A7, that Nomad answers a reconcile that keeps retrying, and that a machine can't come back and go away forever (strong fairness). |

## Security

| ID | Property | Attacker | Tool | Result |
|---|---|---|---|---|
| S1 | A snoozed Mac does no work: snoozed implies paused in Orchard. | C (a resume racing a snooze) | Quint `snooze.qnt` + Go `TestS1_…` | **Failed before this change**: TLC found it in 8 steps. Holds now. |
| S2 | Attempt accounting: evictions are free, quarantine needs losses on 2 machines, and a job gets at most 3 counted attempts. | J (a job that crashes Macs) | Quint `attempts.qnt` | Holds; fails in `attemptsNoBudget` (a fresh attempt record on every rerun). |
| S3 | No Nomad identity for a pool reaches a worker outside that pool. | W | Quint `enrol.qnt` + Go `TestEnrol_OnlyVMsTheReconcilerWouldHaveMade` | **Failed before**: a worker could create a VM of another pool on itself, with grove's exact spec, and Enrol pushed it that pool's identity, and with it that pool's jobs and secrets. Holds now, assuming A3. |
| S4 | After every roll call, each eligible Nomad node is a VM in Orchard, alone, in its own pool. | T, W, C (a leaked node identity) | Quint `enrol.qnt` | Holds. |
| S5 | A `broker` credential reaches only `GET /broker/entries` (the same route also carries, on request with `?vmImagePull=1`, the registry login for that worker's own VM images; no separate route exists for it; likewise the worker's own VMs' Nomad readiness, its request to rebuild its not-joined VMs, and its request for the control plane's `tailscale ssh` test (`ssh=<id>`: fixed command, address from the credential's binding), ride the same poll as a header and the answer). | C | Lean `Auth.lean` | Proved, for every path. |
| S5b | An `emergency:cutoff` credential reaches only `/emergency/cutoff` (`S5b_cutoff_only_cutoff`): a dashboard can pull the kill switch and read its state, and nothing else. | C | Lean `Auth.lean` | Proved, for every path. |
| S6 | `worker:snooze:<w>` reaches only `/workers/<w>/snooze` and `/workers/<w>/wake`. | C | Lean `Auth.lean` | Proved, for every path and worker name. |
| S7 | Scope boundaries: `read` can't submit, cancel or re-key a job; plain `dispatch` can't run a shell job; access, secrets, GitHub, registry pull credentials, VMs, workers and join approval are operator-only. | C, J | Lean `Auth.lean`, a differential test (every route above with hostile parameters, plus 3,000 random paths, each under five methods), and a test of hostile path spellings | Proved for every route, with any parameters. |
| S8 | The broker writes a real token only into `Authorization` or `X-Api-Key`, only for its kind's hosts, only from a live entry, and only to the job's own VM. Other headers leave exactly as the job sent them. | J | Lean `Broker.lean` | Lookup and header swap in Lean: a token leaves only from an entry bound to the address the request came from, and an unbound entry is refused from every address (`unbound_refused`; it used to be honoured from any, the old finding). That the bound address is the job VM's is **not modelled**: the worker's broker resolves `Entry.VM` through the worker's own Tart on each sync and leaves out an entry it can't bind (`Syncer.bind`, `TartSources`), which Go tests cover (`internal/broker/sync_test.go`, `source_test.go`, `proxy_test.go`), and it rests on A6. The Lean changes for this (`lookup`'s unbound case, `lookup_bound`, the stronger `S8_inject_sound`) were written without a Lean toolchain at hand: until `spec/check.sh` has run on them, read them as unchecked. |
| S9 | An artifact path can't leave the job's artifact directory. | C, J | Lean `ArtifactPath.lean` + differential test | Proved. |
| S10 | Job secrets, the private-repo token, the registry pull login, broker credentials and node keys reach only their allowed destinations (the registry pull login: a Linux VM's Docker config, the registry it was armed for, and, in the `GET /broker/entries?vmImagePull=1` answer to the one worker whose pools' VM images it covers, which keeps it in its Orchard process environment only): never argv, a log, an API response, the job record or a VM spec. Job secrets and the private-repo token go into the dispatch payload only, never dispatch meta. | J, C | CodeQL, 5 queries | No flow found. A coverage query finds each secret at its allowed destination, which shows the queries aren't vacuous. The job-secret queries were changed (allowed destination: the payload, no longer `env_json`; dispatch meta is now a leak sink) without CodeQL at hand: until `spec/check.sh` has run with `CODEQL` set, read that row as unchecked. Go tests cover the same thing (`internal/dispatch/secrets_test.go`), and what the templates do with the payload is tested in `nomad/jobs/secrets_test.go`, not modelled. |
| S11 | A shared-pool job's image is its pool's runner image or a digest-pinned image its pool allows (the control plane pins a tag to its digest at submit, or refuses the job), chosen by the control plane; a job with an environment leaves its pool only for a macOS pool that accepts its control-plane-validated native toolchain; the clone token runs only in the runner image or the root source task. | J (a caller choosing its own image, via `environment` or `meta`) | Go tests: `internal/dispatch/environment_test.go`, `internal/dispatch/environment_tag_test.go`, `nomad/jobs/nomadjobs_test.go` | Holds. A caller's `meta.image` used to be copied into dispatch meta; it no longer is. |
| S23 | A shared-pool job lost with its VM or Mac runs at most 3 times (once if it may not be rerun); quarantine needs losses after its script started on 2 machines, or one such loss of a job with the same kind, pool, repo, ref and script as one quarantined in the last 24 h; and once grove ends the job, Nomad holds no copy that could still run. | J (a job that crashes Macs, resubmitted) | Quint `reschedule.qnt` + Go `internal/dispatch/reschedule_test.go` (`TestDecideLost_MatchesModel` compares `decideLost` with the model's verdict on all 1,032 inputs) | **Failed before this change**, two ways: a lost allocation ended the job without stopping its Nomad job, so a copy ran later unwatched (`rescheduleBefore`, `noUnwatchedRun`); and Nomad 2.0.7 replaces a lost allocation even with `reschedule { attempts = 0 }`, unboundedly (`rescheduleBefore`, `atMostMaxRuns`; seen on a real two-node cluster). Grove's own budget is not enough while Nomad replaces: one run too many slips in before the next reconcile (`rescheduleNomadReplaces`), which is why the job templates set `disconnect { replace = false }`. Holds now. |
| S22 | A toolchain cache entry is written only by `_grovetool`, from versions the control plane validated; the job user can't write it. | J (a caller choosing what the macOS worker installs, or poisoning the cache a later job runs from) | Go tests: `internal/dispatch/toolchain_test.go` (Submit alone sets `toolchain_json`, from the validated, re-marshalled spec), `internal/fleet/isolation_test.go` (the installer runs as `_grovetool` from root-owned code, the cache is not writable by `_grovejob`) | Holds. |
| S24 | One job, one watched copy: Nomad never holds two copies of a job that could run; every copy that could run is the one grove's record follows, on a record still open (or on a refused submit's record, while grove hunts the copy down); a job that ended stays ended (Cancel never turns a success into "canceled", a stale reconcile never turns a canceled job back into a running one); Nomad starts a job at most 3 times. | none: grove's own callers racing on one record, and Nomad errors | Quint `lifecycle.qnt` + Go `internal/conformance/lifecycle_test.go` (`TestS24_…`, each a TLC counterexample replayed against the real dispatch service) + 6 mutants | **Failed before this change**, four ways. Nothing serialized the callers that read a job's record and write it back (the 30 s sweep, every API Get and List, a worker's broker sync, Evict, Cancel), so: two of them handling one lost allocation dispatched two reruns, both live, one unwatched (`oneLiveCopy`, `atMostMaxRuns`; reproduced against the real code); a reconcile that read the record before a Cancel wrote it back as running (`endIsFinal`); a reconcile still holding the pre-rerun record marked the job lost while its rerun ran (`noUnwatchedCopy`). Cancel of a finished job overwrote its outcome. And a Dispatch that errored after Nomad committed it (or committed later) was a refusal with nothing recorded, so the copy ran unwatched (`lifecycleBeforeAmbiguous`). Two submits under one idempotency key could also both dispatch. Holds now, assuming A7. |
| I9 | A finished sealed or private job's log stays readable while it is among the newest, whatever the control plane's disk use; moving an older install to that cuts off no job, and a client that comes up unhealthy runs its old config again. A deleted log is never reported as an empty one. | none: a full disk | Quint `joblogs.qnt` + Go `TestHealNomadSandboxClient_…`, `TestLogs_ADeletedLogIsNotAnEmptyOne` | **Failed before this change**: over 80% disk use Nomad deleted a private job's sealed answer 66 ms after the job ended, and grove showed an empty log (`joblogsBefore`). Restarting the client whenever grove looks would cut a job (`joblogsUngated`). Holds now, assuming Nomad's collector acts only on its three limits. |
| I10 | A shared VM keeps the newest ended jobs' logs: an ended job leaves only `./artifacts` and its log, and Nomad deletes ended jobs only over 95% disk use. | none: a full disk | Quint `vmlogs.qnt` + Go `TestBuildStartupScript_KeepsEndedJobsLogs`, `TestAnEndedJobLeavesOnlyItsArtifacts` | **Failed before this change**: a Linux VM's image alone filled 82% of its disk, so Nomad deleted each log as its job ended (`vmlogsBefore`). Either half alone still loses logs (`vmlogsOnlyThreshold`, `vmlogsOnlyCleaned`). Holds for an image, builds and logs that fit in 95%; past that a log can go, and grove says so (I9). |
| A2 | An ended shared-pool job whose `./artifacts` could not be copied says so, and never reads like one that left nothing. | none: a deleted directory, a dropped connection | Quint `lostwork.qnt` + Go `TestSharedPoolJobWhoseFilesAreGoneSaysSo` | **Failed before this change**: a full VM deleted four agents' work and each job read as a success that left nothing (`lostworkBefore`). Either half alone still hides it (`lostworkOnlyDir`, `lostworkOnlyReports`). |
| A3 | A job's log read in pieces arrives whole, each line once. | none: any merge of the two streams | Quint `logresume.qnt` + Go `TestJobLogs_NDJSON_EachStreamResumesOnItsOwn` | **Failed before this change** for a reader resuming by `offset`: it repeated stderr and missed stdout (`logresumeBefore`). `offset` still works that way, for older readers. |
| B2 | An update of `grove serve` with jobs waiting or running loses no job's token: the next process gets every entry through a pipe, and an entry that comes after the copy is refused. No copy is left once the update is over. | none | Quint `handover.qnt` + Go `TestServeHandover_…`, `TestRegistryHandover_…` | **Failed before this change**: a restart forgot every token, so `grove serve` could update only with no job around, which on a busy fleet never came (`handoverBefore`). Without the seal a submit between the copy and the restart loses its token (`handoverUnsealed`). A crash still forgets them. |
| S25 | A worker's test job is the control plane's own fixed one-line job, pinned to one Nomad node it chose from Orchard's VM on the requesting worker (by the bound broker credential's name): no payload, meta, env, image or node name from the request; it is never a dispatched job (no record, no redispatch) and is always purged; a worker gets at most one run at a time and one per 10 minutes (30 s after a failed one), and an answered request id never runs again. | W (a worker or a job VM using the request to run its own code, to reach another worker's VM, or to load the cluster) | Go tests: `nomad/jobs/probe_test.go` (the rendered job: one node constraint, no payload/meta/env, the macOS task as `_grovejob`), `internal/nomadprobe/prober_test.go` (purge always, only that worker's running shared-pool VMs, dedupe, rate limit, one in flight, text capped), `internal/server/handlers_broker_probe_test.go` (only a bound worker credential gets an answer; malformed headers ask for nothing) | Holds. |
| S26 | A private job (docs/PRIVATE-JOBS.md) sends nothing over its VM's network, holds its plaintext and key only in memory while it runs, and once it is over no place holds either: every stored copy is ciphertext under a key that exists nowhere. For every behaviour of the program in the VM (prints, writes files, phones home) and of the fleet (VM lost, job never starts). | J (the model server), T, W (the worker Mac's user reading the VM's disk) | Lean `PrivateJob.lean` (`main_safe`, one `control_*` per rule) + `admit_ok_iff`; Go `TestS26_AdmitIsTheLeanAdmit` compares `privatejob.Admit` with the Lean `admit` on all 131,072 inputs | Proved for the model. The rules `keyInMemory`, `helperOwnsOutput` and `ramOnly` are not wired into dispatch and the sealed runner yet (docs/PRIVATE-JOBS.md "Status"); assumptions P1-P8 there. |
| S27 | The runner keeps only sealed frame lines (`gpj1:` then base64url) of a private job's output. | J | Lean `PrivateJob.lean` (`kept_is_frame`, `filter_alone_keeps_logs_clear`) + Go `TestS27_KeepOutputIsTheLeanKeepLine` (generated, hostile and 3,000 random lines) | Proved; the runner's use of it is the wiring step. |

### How the models are tied to the code

A model proves things about itself. Three kinds of check make the build break when the Go code
stops doing what the model says:

- **Trace replay (S1, L1, L2).** `spec/check.sh` samples 1,000 random traces of the fixed snooze
  model (`snoozeMBT`, `snoozeMBTFresh`: every writer, a second snooze request, one failed Orchard
  resume) with `quint run --out-itf`. `TestSnoozeConformsToModel` replays each against the real
  code: `snooze.Engage`, `snooze.Wake`, `POST /workers/{name}/pause` and `/resume` on the real
  HTTP server, `health.Monitor.Tick` and `snooze.Expirer.Tick`, with a fake Orchard. After every
  request it compares Orchard's pause bit and the recorded reasons with the model's state. The
  chain is: every writer holds the worker's lock, so requests serialize (`TestS1_WritersHoldTheWorkersLock`,
  under `-race`); each request does what the model's step does (the replay); and the model has
  the properties (TLC).
- **Differential tests (S5-S7, S9).** The Lean decisions run as a binary and are compared with the
  Go functions on every route pair and on hostile paths.
- **Scenario tests (L4, L6, S3, L2).** The counterexamples TLC found, replayed against the real
  packages, plus a 500-fleet property test for convergence.

`spec/mutants.py` then puts each old bug back into a scratch copy, one at a time, and requires a
conformance test to fail on it. A mutant that survives, or whose code is gone, fails the build.
It holds 12: the 6 S24 bugs above (`TestS24_…`), and Engage marking a lapsed snooze's pause external, Wake and the Expirer clearing
before resuming, resume going through while snoozed, pause skipping the operator reason, and Wake
without the lock. Three more put back a private-job bug each (S26, S27): `Admit` letting meta
through, `KeepOutput` keeping a line with a `+`, and `Keys.Take` keeping the key it handed over.

The replay found one bug the model checks couldn't, because the Go code and the model disagreed:
snoozing a Mac again after its snooze lapsed but before the Expirer cleared it recorded the pause
as external, so the Mac stayed paused after the new snooze ended. `Engage` now treats a recorded
snooze, lapsed or not, as grove's own pause.

### What the fixes in this change are

- **Snooze races (S1, L1, L2).** Every writer of a worker's pause state holds that worker's lock
  (`snooze.Store.Lock`), from reading Orchard to its last write: Engage, Wake, the Expirer,
  `worker pause` and `worker resume`, and the health monitor. Wake and the Expirer resume the worker
  *before* they clear the snooze, so a failed resume leaves a lapsed snooze for the next pass,
  not a pause with no reason.
- **Snooze end (L4).** `PoolHealth.WaitReason` also holds a job for a snooze that lapsed but isn't
  cleared yet, and for one that ended (`snooze.Store.EndedAt`) after the fleet observation it has
  was listed (`Plan.ListedAt`).
- **Pool-crossing identity (S3).** `Reconciler.Enrol` enrols a VM only on a worker its pool's
  selector matches, that Orchard lists, and that Plan wouldn't block.

- **One job, one watched copy (S24, L12).** Every writer of a job's record (reconcile, Cancel,
  Evict's requeue, the refused-dispatch sweep, artifact expiry) holds that job's lock
  (`dispatch.service.lockJob`) from reading the record to its last write, and reads the record under
  it, never a caller's older copy. Cancel of a finished job changes nothing. Submit dispatches with
  the job's id as Nomad's idempotency token (`nomad.TokenDispatcher`); when the Dispatch answers
  with an error, grove stops any copy with that token, keeps a failed record of the refused submit
  (`NotDispatched`, never returned for an idempotency key), and the reconcile sweep keeps looking
  for a late copy until the window of A7 has passed. Submits under one idempotency key are
  serialized.

### Assumptions (where a proof stops)

- **A1.** Go's `ServeMux` cleans a path before routing, so `requiredScope` sees the path of the
  route that serves the request. `TestSpec_NoSpellingOfAnOperatorRouteGetsPastAuth` checks it.
- **A2.** Nomad's strict client introduction refuses a client with no TLS, another CA's
  certificate, no token, or a token for another node pool. `internal/install/nomadtls_integration_test.go`
  checks it against real Nomad.
- **A3.** A worker's Orchard credential can't exec into, or port-forward to, VMs on other Macs.
  **Upstream Orchard doesn't give this** (review finding H9: `compute:connect` is fleet-wide). Until
  the Orchard fork scopes worker credentials, a compromised Mac can reach other Macs' VMs directly,
  and S3 is only as strong as that.
- **A4.** Time: grove serve ticks every 30 s, and Orchard's TTL counts from a VM's creation.
- **A5.** Model sizes: lifecycle uses one job, two reconcilers and one Cancel, and up to 6 Nomad copies;
  snooze uses one worker and six concurrent writers; dispatch uses one job
  and one worker; attempts uses 3 machines, 2 evictions and 1 drain; enrolment uses 2 workers and
  2 pools. TLC explores every interleaving within those bounds.
- **A7.** A Dispatch Nomad hasn't committed within 10 minutes of answering it with an error never
  commits. Grove keeps looking for, and stopping, a copy carrying the refused job's idempotency
  token for that long (`dispatchCommitWindow`); a later commit would run unwatched.
- **A6.** A VM's address: vmnet's shared network doesn't let one VM send from another VM's
  address, Tart reports the address a running VM actually holds (`tart ip`, from the DHCP lease
  of its MAC), and Orchard runs VM `<name>` as the local Tart VM `orchard-<name>-<uid>-<restarts>`.
  S8's VM binding is only as strong as these, and none is checked against a real Mac by a test here.

### Not covered here (still open from the security review)

- **C2**, in part: named secrets left `env_json` for the dispatch payload (S10 now counts dispatch
  meta as a leak). What remains is that Nomad keeps a dispatched job's payload, so a Nomad token
  that can read jobs can read it; nothing here models Nomad's ACLs.
- **H4**: sender-bound secrets.
- **H9**: per-worker Orchard scope (see A3).
- **M5, M7, M10, M13, M14, L12**: none of these is modelled.

## Running it

```
spec/check.sh     # needs quint, TLA2TOOLS_JAR, java, lake (Lean 4.35.0), go; CODEQL for S10
lake env formal/specify gate --base origin/main --no-cache     # Specify's gate; needs ael too
```

The Lake project (`../lakefile.toml`, `../lean-toolchain`) sits at the repository root with its
sources here in `lean/`, which is where Specify and its CI workflow look for it.

`../openspec/specs/` holds the properties as [OpenSpec](https://github.com/Fission-AI/OpenSpec)
requirements, one file per area, each with its property ID. Under a requirement, `Formal:` lines
name its Quint properties (checked by TLC, temporal ones included, each with the "before" model
that must fail where one exists) and Lean theorems, `Verify: test` lines name the Go tests that tie
it to the code, and `Implementation:` lines name the production files.
[Specify](https://github.com/gm2211/specify)'s gate reruns those links, reads the test results
`spec/check.sh` wrote to `reports/junit.xml`, runs AEL on `../.ael/` (grove's components and the
imports that must never appear, with one injected forbidden import that has to be caught) and
compares everything with `../formal/specify.lock`: removing a link, flipping an expectation or
editing a linked property needs an OpenSpec change that names the requirement. In CI the `spec`
job runs `spec/check.sh` and uploads the report, and the `formal` job runs the gate through
Specify's reusable workflow and posts its table on the pull request.

The policy is `incremental` (`../formal/specify.json`). `../formal/specify.baseline.json` records
what was not covered when the requirements moved here, so it stays visible and can only shrink:
properties with no model that makes them fail (L3, L4, L5, L7, L10, L11, S2 and S4 have all
gained one since), a liveness property with no Go test (L3, L5 and L11 have gained theirs), and the
production files no requirement names yet. S10's CodeQL queries and the mutants stay with the rows above; the gate
does not run them.

To check one model by hand:
`quint verify quint/snooze.qnt --main=snoozeAll --backend=tlc --invariant=snoozedMeansPaused`.

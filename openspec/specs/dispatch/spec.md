# Dispatching and retrying jobs

## Purpose

A job is queued per pool, retried on lost attempts, and failed only when no worker could ever
run it. Evicted attempts are free.

## Requirements

### Requirement: L3 every-job-finishes

Grove SHALL ensure that every job reaches a terminal state.

#### Scenario: Orphaned job

- **WHEN** a job loses its Nomad record and no client polls it
- **THEN** the reconcile sweep eventually ends the job

L3. Temporal property (terminates in dispatch.qnt), checked by TLC in spec/check.sh.

- Formal: quint spec/quint/dispatch.qnt terminates temporal main=dispatchFixed
- Implementation: internal/dispatch/service.go
- Test-source: internal/dispatch/service_test.go
- Verify: test TestRunReconciler_MarksOrphanedJobLostWithoutAnyGetCall

### Requirement: L4 snooze-never-fails-a-job

Grove SHALL ensure that a job queued only because its pool's workers are snoozed is never failed
for it, and runs once the snooze ends.

#### Scenario: Last worker snoozed

- **WHEN** the only matching worker is snoozed
- **THEN** the job waits and can run after the snooze

L4. Failed before v0.1.28 in the up to 60 s between a snooze ending and the next fleet tick. The
"runs once the snooze ends" half is temporal (runsAfterSnooze), checked by TLC; Go test TestL4
in internal/conformance.

- Formal: quint spec/quint/dispatch.qnt neverFailedForSnooze invariant main=dispatchFixed
- Formal: quint spec/quint/dispatch.qnt neverLost invariant main=dispatchFixed
- Formal: quint spec/quint/dispatch.qnt runsAfterSnooze temporal main=dispatchFixed
- Formal: quint spec/quint/dispatch.qnt neverFailedForSnooze invariant main=dispatchBuggy expect=fails
- Formal: quint spec/quint/dispatch.qnt runsAfterSnooze temporal main=dispatchBuggy expect=fails
- Formal: quint spec/quint/dispatch.qnt operatorPauseFailsFast temporal main=dispatchOperator
- Formal: quint spec/quint/dispatch.qnt neverFailedForSnooze main=dispatchFixed mode=simulate max-steps=30 samples=2000 seed=1
- Formal: quint spec/quint/dispatch.qnt neverLost main=dispatchFixed mode=simulate max-steps=30 samples=2000 seed=1
- Implementation: internal/dispatch/service.go
- Test-source: internal/conformance/snooze_end_test.go
- Verify: test TestL4_JobQueuedBehindSnoozeSurvivesSnoozeEnd

### Requirement: L5 sealed-jobs-terminate

Grove SHALL ensure that a sealed-pool job terminates, given that owners snooze its Macs and VMs
drain only finitely often.

#### Scenario: Sealed job loses its VM

- **WHEN** a sealed job exhausts its retry budget
- **THEN** the job ends without another attempt

L5. Temporal property (terminates in attempts.qnt), checked by TLC over 40,544 states.

- Formal: quint spec/quint/attempts.qnt terminates temporal main=attemptsRetry
- Formal: quint spec/quint/attempts.qnt terminates temporal main=attemptsNoRetry
- Implementation: internal/dispatch/attempts.go
- Test-source: internal/dispatch/attempts_test.go
- Test-source: internal/dispatch/service_test.go
- Verify: test TestGet_SealedPoolExit125IsLost
- Verify: test TestGet_AttemptsAndQuarantine

### Requirement: S2 fair-attempt-accounting

Grove SHALL ensure that evictions never count against a job, quarantine needs losses on two
machines, and a job gets at most three counted attempts.

#### Scenario: Eviction

- **WHEN** a worker evicts a job
- **THEN** the eviction consumes no counted attempt

S2. Attacker J (a job that crashes Macs). Exhaustive TLC check in spec/check.sh.

- Formal: quint spec/quint/attempts.qnt accounting invariant main=attemptsRetry
- Formal: quint spec/quint/attempts.qnt accounting invariant main=attemptsNoRetry
- Formal: quint spec/quint/attempts.qnt accounting main=attemptsRetry mode=simulate max-steps=30 samples=2000 seed=1
- Implementation: internal/dispatch/attempts.go
- Test-source: internal/dispatch/attempts_test.go
- Verify: test TestGet_AttemptsAndQuarantine

### Requirement: S23 shared-lost-jobs-run-within-budget

Grove SHALL ensure that a shared-pool job lost with its VM or Mac runs at most three times, once
if it may not be rerun; quarantine needs losses after its script started on two machines, or one
such loss of a job like one already quarantined; and once grove ends the job, Nomad holds no
copy of it that could still run.

#### Scenario: Repeated losses

- **WHEN** a retryable shared job loses its third counted run
- **THEN** Grove stops the job without starting a fourth run

S23. Attacker J (a job that crashes Macs, resubmitted). Nomad 2.0.7 replaces a lost allocation
even with reschedule attempts = 0; the model's rescheduleNomadReplaces instance shows the extra
run that lets in, and rescheduleBefore the unwatched copy the old grove left. Exhaustive TLC
checks in spec/check.sh; Go tests in internal/dispatch/reschedule_test.go.

- Formal: quint spec/quint/reschedule.qnt accounting invariant main=rescheduleRetry
- Formal: quint spec/quint/reschedule.qnt accounting invariant main=rescheduleNoRetry
- Formal: quint spec/quint/reschedule.qnt accounting invariant main=reschedulePoisoned
- Formal: quint spec/quint/reschedule.qnt atMostMaxRuns invariant main=rescheduleNomadReplaces expect=fails
- Formal: quint spec/quint/reschedule.qnt noUnwatchedRun invariant main=rescheduleBefore expect=fails
- Formal: quint spec/quint/reschedule.qnt atMostMaxRuns invariant main=rescheduleBefore expect=fails
- Formal: quint spec/quint/reschedule.qnt endedMeansStopped invariant main=rescheduleBeforeNoRetry expect=fails
- Formal: quint spec/quint/reschedule.qnt accounting main=rescheduleRetry mode=simulate max-steps=30 samples=2000 seed=1
- Implementation: internal/dispatch/reschedule.go
- Test-source: internal/dispatch/reschedule_test.go
- Verify: test TestDecideLost_MatchesModel
- Verify: test TestReschedule_LostOnTwoMachinesIsQuarantined

### Requirement: L11 shared-jobs-terminate

Grove SHALL ensure that every shared-pool job ends, however often its VMs and Macs go away.

#### Scenario: Machines disappear

- **WHEN** a shared job repeatedly loses its machine
- **THEN** the job eventually reaches a terminal state

L11. Temporal property (terminates in reschedule.qnt), checked by TLC.

- Formal: quint spec/quint/reschedule.qnt terminates temporal main=rescheduleRetry
- Formal: quint spec/quint/reschedule.qnt terminates temporal main=rescheduleNoRetry
- Formal: quint spec/quint/reschedule.qnt terminates temporal main=reschedulePoisoned
- Implementation: internal/dispatch/reschedule.go
- Test-source: internal/dispatch/reschedule_test.go
- Verify: test TestReschedule_BudgetEndsItLostAfterMaxAttempts

### Requirement: S24 one-job-one-watched-copy

Grove SHALL ensure that Nomad never holds two copies of a job that could run; every copy that
could run is the one grove's record follows, on a record still open or a refused submit's record
while grove hunts the copy down; a job that ended stays ended; Nomad starts a job at most 3
times.

#### Scenario: Concurrent reconciliation

- **WHEN** two callers reconcile one lost job concurrently
- **THEN** at most one replacement can run

S24. No attacker: grove's own callers racing on one record (the sweep, API reads, broker syncs,
Evict, Cancel), and a Nomad that fails a Dispatch it committed. lifecycleBefore and
lifecycleBeforeAmbiguous show the four ways it failed before the per-job lock and the
idempotency-token sweep. Exhaustive TLC checks in spec/check.sh; the counterexamples replayed
against the real code in internal/conformance/lifecycle_test.go.

- Formal: quint spec/quint/lifecycle.qnt safe invariant main=lifecycleFixed
- Formal: quint spec/quint/lifecycle.qnt safe invariant main=lifecycleFixedNoRetry
- Formal: quint spec/quint/lifecycle.qnt oneLiveCopy invariant main=lifecycleBefore expect=fails
- Formal: quint spec/quint/lifecycle.qnt noUnwatchedCopy invariant main=lifecycleBefore expect=fails
- Formal: quint spec/quint/lifecycle.qnt endIsFinal invariant main=lifecycleBefore expect=fails
- Formal: quint spec/quint/lifecycle.qnt atMostMaxRuns invariant main=lifecycleBefore expect=fails
- Formal: quint spec/quint/lifecycle.qnt noUnwatchedCopy invariant main=lifecycleBeforeAmbiguous expect=fails
- Formal: quint spec/quint/lifecycle.qnt neverRerun invariant main=lifecycleFixed expect=fails
- Formal: quint spec/quint/lifecycle.qnt neverCanceled invariant main=lifecycleFixed expect=fails
- Formal: quint spec/quint/lifecycle.qnt refusedCopyNeverStopped invariant main=lifecycleFixed expect=fails
- Implementation: internal/dispatch/service.go
- Test-source: internal/conformance/lifecycle_test.go
- Verify: test TestS24_ConcurrentReconcilesRerunALostJobOnce
- Verify: test TestS24_CancelRacingAReconcileStaysCanceled

### Requirement: L12 every-submit-settles

Grove SHALL ensure that every submit settles: an accepted job ends, a refused one leaves nothing
in Nomad that could run, and once a job has ended no copy of it is left queued or running.

#### Scenario: Ambiguous dispatch

- **WHEN** Nomad commits a dispatch but reports failure
- **THEN** Grove finds and stops the refused copy

L12. Temporal property (settles in lifecycle.qnt), checked by TLC.

- Formal: quint spec/quint/lifecycle.qnt settles temporal main=lifecycleFixed
- Formal: quint spec/quint/lifecycle.qnt settles temporal main=lifecycleFixedNoRetry
- Formal: quint spec/quint/lifecycle.qnt settles temporal main=lifecycleBefore expect=fails
- Implementation: internal/dispatch/service.go
- Test-source: internal/conformance/lifecycle_test.go
- Verify: test TestS24_RefusedDispatchLeavesNoCopy
- Verify: test TestS24_CancelOfAFinishedJobKeepsItsOutcome

### Requirement: S11 job-image-is-allowlisted-and-pinned

Grove SHALL ensure that a shared-pool job's image is its pool's runner image or a digest-pinned
image its pool allows (the control plane pins a tag to its digest at submit), chosen by the
control plane; a job never leaves its pool for one of another OS, and an environment job moves
only to a pool that accepts its control-plane-validated native toolchain; the clone token runs
only in the runner image or the root source task.

#### Scenario: Caller overrides image

- **WHEN** a caller supplies an image in job metadata
- **THEN** the control plane ignores that override

S11. Attacker J (a caller choosing its own image through the request's environment or its meta).
A tag is accepted only for an allowed repository, and only once the control plane has resolved
it to a digest through the registry (internal/registryauth); a tag it cannot resolve is refused,
never used as it is. Submit refuses an environment with no registry, an unallowed repository, an
unresolvable tag, a sealed pool, a macOS pool without a validated toolchain, or a non-build
kind; fallbackTarget never moves a job across OSes (PoolConfig.OS) and moves an environment job
only to a pool with toolchains enabled and only when it carries a toolchain; build.nomad.hcl's
source task stays on the runner image. Go tests in internal/dispatch/environment_test.go,
internal/dispatch/toolchain_test.go and nomad/jobs/nomadjobs_test.go.

- Formal: none (Go tests exercise image policy and fallback)
- Implementation: internal/dispatch/environment.go
- Test-source: internal/dispatch/environment_test.go
- Verify: test TestSubmit_CallerMetaImageIsNeverForwarded
- Verify: test TestSubmit_RejectsEnvironmentThePoolCannotHonour

### Requirement: S22 toolchain-cache-is-written-only-by-grovetool

Grove SHALL ensure that a toolchain cache entry is written only by _grovetool, from versions the
control plane validated; the job user can't write it.

#### Scenario: Invalid tool version

- **WHEN** a request specifies an unsupported tool version
- **THEN** Grove rejects it before the installer runs

S22. Attacker J (a caller choosing what the macOS worker installs, or poisoning the cache a
later job runs from). Submit validates the toolchain (exact versions, fixed tools, known rust
components, at most 1 KiB), re-marshals it and is the only place toolchain_json and
toolchain_hash are set; a redispatch carries both unchanged. On the worker the installer runs as
_grovetool from root-owned code and _grovejob can't write the cache. Go tests in
internal/dispatch/toolchain_test.go and internal/fleet/isolation_test.go.

- Formal: none (Go tests check validation and installer permissions)
- Implementation: internal/dispatch/toolchain.go
- Test-source: internal/dispatch/toolchain_test.go
- Test-source: internal/fleet/toolchain_test.go
- Verify: test TestValidateToolchain
- Verify: test TestMacOSToolchainUserAndInstaller

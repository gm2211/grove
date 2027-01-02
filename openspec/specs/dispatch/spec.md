# dispatch Specification

## Purpose

A job is queued per pool, rerun when an attempt is lost, and failed only when no worker could ever
run it. Evicted attempts are free. A job is one record naming one Nomad copy.

## Requirements

### Requirement: L3 Every job finishes

Every job SHALL reach a terminal state.

- Formal: quint spec/quint/dispatch.qnt terminates temporal main=dispatchFixed
- Formal: quint spec/quint/dispatch.qnt terminates temporal main=dispatchRunForever expect=fails
- Verify: test TestGet_ReconcilesFromAllocations
- Verify: test TestGet_StuckPendingPastTimeoutMarksLost
- Verify: test TestCancel_MarksCanceledAndStopsQuerying
- Implementation: internal/dispatch/service.go
- Test-source: internal/dispatch/service_test.go

#### Scenario: A queued job

- **WHEN** a job is submitted to a pool
- **THEN** it ends succeeded, failed, canceled or lost

### Requirement: L4 A snooze never fails a job

A job queued only because its pool's workers are snoozed SHALL NOT be failed for it, and SHALL run
once the snooze ends. A job whose only workers an operator paused SHALL fail fast.

- Invariant: yes
- Formal: quint spec/quint/dispatch.qnt neverFailedForSnooze main=dispatchFixed
- Formal: quint spec/quint/dispatch.qnt neverFailedForSnooze main=dispatchBuggy expect=fails
- Formal: quint spec/quint/dispatch.qnt neverLost main=dispatchFixed
- Formal: quint spec/quint/dispatch.qnt neverLost main=dispatchClockRuns expect=fails
- Formal: quint spec/quint/dispatch.qnt runsAfterSnooze temporal main=dispatchFixed
- Formal: quint spec/quint/dispatch.qnt runsAfterSnooze temporal main=dispatchBuggy expect=fails
- Formal: quint spec/quint/dispatch.qnt operatorPauseFailsFast temporal main=dispatchOperator
- Formal: quint spec/quint/dispatch.qnt operatorPauseFailsFast temporal main=dispatchFixed expect=fails
- Verify: test TestL4_JobQueuedBehindSnoozeSurvivesSnoozeEnd
- Implementation: internal/dispatch/placement.go
- Implementation: internal/fleet/poolhealth.go
- Test-source: internal/conformance/snooze_end_test.go

#### Scenario: The snooze ends before the next fleet tick

- **WHEN** a snooze ends while a job waits and the fleet observation is up to 60 s old
- **THEN** the job stays pending and is not failed as every worker is paused

### Requirement: L5 Sealed-pool jobs terminate

A sealed-pool job SHALL terminate, given that owners snooze its Macs and VMs drain only finitely
often.

- Formal: quint spec/quint/attempts.qnt terminates temporal main=attemptsRetry
- Formal: quint spec/quint/attempts.qnt terminates temporal main=attemptsNoRetry
- Formal: quint spec/quint/attempts.qnt terminates temporal main=attemptsNoBudget expect=fails
- Verify: test TestRun_RerunsALostJobOnAnotherMachine
- Verify: test TestRun_QuarantinesAJobLostOnTwoMachines
- Verify: test TestRunMacOS_Timeout
- Implementation: internal/sandbox/runner.go
- Implementation: internal/sandbox/attempts.go
- Test-source: internal/sandbox/retry_test.go

#### Scenario: A sealed job is evicted and lost

- **WHEN** a sealed job's Mac is snoozed and a later attempt is lost
- **THEN** the job still ends

### Requirement: S2 Attempt accounting is fair

Evictions SHALL NOT count against a job, quarantine SHALL need losses on two machines, and a job
SHALL get at most three counted attempts.

- Invariant: yes
- Formal: quint spec/quint/attempts.qnt accounting main=attemptsRetry
- Formal: quint spec/quint/attempts.qnt accounting main=attemptsNoRetry
- Formal: quint spec/quint/attempts.qnt accounting main=attemptsNoBudget expect=fails
- Verify: test TestRun_QuarantinesAJobLostOnTwoMachines
- Verify: test TestRun_LostTwiceOnOneMachineIsNotQuarantined
- Verify: test TestAttemptLog_EvictedDoesNotCount
- Implementation: internal/sandbox/attempts.go
- Implementation: internal/dispatch/attempts.go
- Test-source: internal/sandbox/retry_test.go
- Test-source: internal/sandbox/snooze_test.go

#### Scenario: Two losses on one machine

- **WHEN** a job is lost twice on the same Mac
- **THEN** it is not quarantined

#### Scenario: An evicted attempt

- **WHEN** a snooze evicts a running attempt
- **THEN** the attempt does not count toward the three

### Requirement: S23 A lost shared-pool job runs within its budget

A shared-pool job lost with its VM or Mac SHALL run at most three times, once if it may not be
rerun. Quarantine SHALL need losses after its script started on two machines, or one such loss of a
job like one already quarantined. Once grove ends the job, Nomad SHALL hold no copy of it that could
still run.

- Invariant: yes
- Formal: quint spec/quint/reschedule.qnt accounting main=rescheduleRetry
- Formal: quint spec/quint/reschedule.qnt accounting main=rescheduleNoRetry
- Formal: quint spec/quint/reschedule.qnt accounting main=reschedulePoisoned
- Formal: quint spec/quint/reschedule.qnt accounting main=rescheduleBefore expect=fails
- Formal: quint spec/quint/reschedule.qnt atMostMaxRuns main=rescheduleRetry
- Formal: quint spec/quint/reschedule.qnt atMostMaxRuns main=rescheduleNomadReplaces expect=fails
- Formal: quint spec/quint/reschedule.qnt atMostMaxRuns main=rescheduleBefore expect=fails
- Formal: quint spec/quint/reschedule.qnt noUnwatchedRun main=rescheduleRetry
- Formal: quint spec/quint/reschedule.qnt noUnwatchedRun main=rescheduleBefore expect=fails
- Formal: quint spec/quint/reschedule.qnt endedMeansStopped main=rescheduleNoRetry
- Formal: quint spec/quint/reschedule.qnt endedMeansStopped main=rescheduleBeforeNoRetry expect=fails
- Verify: test TestDecideLost_MatchesModel
- Verify: test TestReschedule_BudgetEndsItLostAfterMaxAttempts
- Verify: test TestReschedule_LostOnTwoMachinesIsQuarantined
- Verify: test TestReschedule_NomadsReplacementIsTheRerunAndStaysInBudget
- Verify: test TestReschedule_FailedStopKeepsTheJobAndRetries
- Implementation: internal/dispatch/reschedule.go
- Implementation: nomad/jobs/build.nomad.hcl
- Implementation: nomad/jobs/shell.nomad.hcl
- Implementation: nomad/jobs/agent.nomad.hcl
- Test-source: internal/dispatch/reschedule_test.go

#### Scenario: Nomad replaces a lost allocation

- **WHEN** a VM is lost and Nomad would start a replacement by itself
- **THEN** the job templates keep the allocation unknown and grove's rerun is the only new copy

#### Scenario: The stop fails

- **WHEN** grove ends a lost job and stopping its Nomad job fails
- **THEN** the job stays non-terminal and the stop is retried

### Requirement: L11 Shared-pool jobs terminate

Every shared-pool job SHALL end, however often its VMs and Macs go away.

- Formal: quint spec/quint/reschedule.qnt terminates temporal main=rescheduleRetry
- Formal: quint spec/quint/reschedule.qnt terminates temporal main=rescheduleNoRetry
- Formal: quint spec/quint/reschedule.qnt terminates temporal main=reschedulePoisoned
- Formal: quint spec/quint/reschedule.qnt terminates temporal main=rescheduleNoBudget expect=fails
- Verify: test TestReschedule_BudgetEndsItLostAfterMaxAttempts
- Implementation: internal/dispatch/reschedule.go
- Test-source: internal/dispatch/reschedule_test.go

#### Scenario: Machines keep leaving

- **WHEN** a job's machine is lost on every attempt
- **THEN** the job ends lost or quarantined within its budget

### Requirement: S24 One job has one watched copy

Nomad SHALL never hold two copies of a job that could run. Every copy that could run SHALL be the
one grove's record follows, on a record still open or a refused submit's record while grove hunts
the copy down. A job that ended SHALL stay ended, and Nomad SHALL start a job at most three times.

- Invariant: yes
- Formal: quint spec/quint/lifecycle.qnt safe main=lifecycleFixed
- Formal: quint spec/quint/lifecycle.qnt safe main=lifecycleFixedNoRetry
- Formal: quint spec/quint/lifecycle.qnt safe main=lifecycleBefore expect=fails
- Formal: quint spec/quint/lifecycle.qnt oneLiveCopy main=lifecycleFixed
- Formal: quint spec/quint/lifecycle.qnt oneLiveCopy main=lifecycleBefore expect=fails
- Formal: quint spec/quint/lifecycle.qnt noUnwatchedCopy main=lifecycleFixed
- Formal: quint spec/quint/lifecycle.qnt noUnwatchedCopy main=lifecycleBefore expect=fails
- Formal: quint spec/quint/lifecycle.qnt noUnwatchedCopy main=lifecycleBeforeAmbiguous expect=fails
- Formal: quint spec/quint/lifecycle.qnt endIsFinal main=lifecycleFixed
- Formal: quint spec/quint/lifecycle.qnt endIsFinal main=lifecycleBefore expect=fails
- Formal: quint spec/quint/lifecycle.qnt atMostMaxRuns main=lifecycleFixed
- Formal: quint spec/quint/lifecycle.qnt atMostMaxRuns main=lifecycleBefore expect=fails
- Formal: quint spec/quint/lifecycle.qnt neverRerun main=lifecycleFixed expect=fails
- Formal: quint spec/quint/lifecycle.qnt neverCanceled main=lifecycleFixed expect=fails
- Formal: quint spec/quint/lifecycle.qnt refusedCopyNeverStopped main=lifecycleFixed expect=fails
- Verify: test TestS24_ConcurrentReconcilesRerunALostJobOnce
- Verify: test TestS24_CancelRacingAReconcileStaysCanceled
- Verify: test TestS24_CancelOfAFinishedJobKeepsItsOutcome
- Verify: test TestS24_RefusedDispatchLeavesNoCopy
- Verify: test TestS24_ConcurrentSubmitsWithOneKeyDispatchOnce
- Implementation: internal/dispatch/service.go
- Implementation: internal/dispatch/store.go
- Implementation: internal/dispatch/reschedule.go
- Implementation: internal/nomad/nomad.go
- Test-source: internal/conformance/lifecycle_test.go

#### Scenario: Two reconciles see one lost allocation

- **WHEN** the sweep and an API read handle the same lost job at once
- **THEN** exactly one rerun is dispatched

#### Scenario: Cancel of a finished job

- **WHEN** a job that succeeded is canceled
- **THEN** its outcome stays succeeded

### Requirement: L12 Every submit settles

Every submit SHALL settle: an accepted job ends, a refused one leaves nothing in Nomad that could
run, and once a job has ended no copy of it is left queued or running.

- Formal: quint spec/quint/lifecycle.qnt settles temporal main=lifecycleFixed
- Formal: quint spec/quint/lifecycle.qnt settles temporal main=lifecycleFixedNoRetry
- Formal: quint spec/quint/lifecycle.qnt settles temporal main=lifecycleBefore expect=fails
- Verify: test TestS24_RefusedDispatchLeavesNoCopy
- Implementation: internal/dispatch/service.go
- Test-source: internal/conformance/lifecycle_test.go

#### Scenario: Nomad fails a Dispatch it committed

- **WHEN** Dispatch returns an error after Nomad accepted the job
- **THEN** grove stops the copy with that idempotency token before the refusal is final

### Requirement: S11 A job's image is allow-listed and pinned

A shared-pool job's image SHALL be its pool's runner image or a digest-pinned image its pool allows,
chosen by the control plane, which pins a tag to its digest at submit or refuses the job. A job
SHALL NOT leave its pool for one of another OS, and the clone token SHALL run only in the runner
image or the root source task. The images a pool allows SHALL be those its fleet.yaml lists when the
job is submitted, or the last list that loaded while the file does not.

- Verify: test TestSubmit_ReadsTheImageAllowListAtEachSubmit
- Verify: test TestAllowedImagesFollowsTheFleetFile
- Verify: test TestSubmit_CallerMetaImageIsNeverForwarded
- Verify: test TestSubmit_RejectsEnvironmentThePoolCannotHonour
- Verify: test TestSubmit_PinsAnEnvironmentTagToItsDigest
- Verify: test TestSubmit_RejectsATagItCannotResolve
- Verify: test TestFallback_EnvironmentNeverFallsBack
- Verify: test TestValidateEnvironmentImage
- Verify: test TestDispatchAsksForAJobImage
- Implementation: internal/cli/dispatch.go
- Implementation: internal/cli/serve.go
- Implementation: internal/dispatch/environment.go
- Implementation: internal/dispatch/fallback.go
- Implementation: internal/dispatch/placement.go
- Implementation: internal/dispatch/service.go
- Implementation: internal/registryauth/resolve.go
- Test-source: internal/dispatch/environment_test.go
- Test-source: internal/dispatch/environment_tag_test.go
- Test-source: internal/cli/dispatch_test.go
- Test-source: internal/cli/serve_images_test.go

#### Scenario: A caller names its own image in meta

- **WHEN** a build request carries meta.image
- **THEN** the value is not forwarded and the task runs the pool's runner image

#### Scenario: An unresolvable tag

- **WHEN** an environment image tag cannot be resolved to a digest
- **THEN** the job is rejected naming the image

#### Scenario: An image allowed while grove runs

- **WHEN** the operator adds an image to a pool's `environments.allow` and a job naming it is submitted
- **THEN** the job runs in it, and `grove serve` was not restarted

### Requirement: S22 Only _grovetool writes the toolchain cache

A toolchain cache entry SHALL be written only by _grovetool, from versions the control plane
validated, and the job user SHALL NOT be able to write it.

- Verify: test TestValidateToolchain
- Verify: test TestSubmit_ToolchainSetsMetaFromCanonicalForm
- Verify: test TestRedispatch_ToolchainCarriedAndFailsClosed
- Implementation: internal/dispatch/toolchain.go
- Implementation: internal/fleet/toolchain.go
- Test-source: internal/dispatch/toolchain_test.go
- Test-source: internal/fleet/toolchain_test.go

#### Scenario: A caller sends its own toolchain bytes

- **WHEN** a request carries a toolchain with an unknown tool or field
- **THEN** submit refuses it and toolchain_json is set only from the re-marshalled valid spec

### Requirement: S25 A worker's test job is the control plane's own

A worker's test job SHALL be the control plane's fixed one-line job pinned to one Nomad node it
chose from Orchard's VMs on the requesting worker, with no payload, meta, env, image or node name
from the request. It SHALL never be a dispatched job, SHALL always be purged, and a worker SHALL get
at most one run at a time and one per 10 minutes.

- Verify: test TestProbeJobIsOneFixedCommandOnOneNode
- Verify: test TestRun_OneVMPassesAndTheJobIsPurged
- Verify: test TestRun_NeverTouchesAnotherWorkersVMsOrSealedGPUOrStoppedOnes
- Verify: test TestRequest_DedupesRateLimitsAndOneRunPerWorker
- Verify: test TestRun_AnAcceptedJobGetsTimeToPullItsImage
- Verify: test TestRunNomadProbe
- Verify: test TestBrokerEntries_ProbeIsTheBoundWorkersOwn
- Verify: test TestBrokerEntries_ProbeNeverForGPUNodesOrUnboundCredentials
- Implementation: internal/nomadprobe/prober.go
- Implementation: internal/install/nomadjoin.go
- Implementation: internal/server/handlers_broker_probe.go
- Implementation: nomad/jobs/probe.nomad.hcl
- Test-source: internal/nomadprobe/prober_test.go
- Test-source: internal/install/nomadjoin_test.go
- Test-source: internal/server/handlers_broker_probe_test.go
- Test-source: nomad/jobs/probe_test.go

#### Scenario: A worker asks twice

- **WHEN** a worker sends a second probe request within 10 minutes of a passing run
- **THEN** no second run starts

#### Scenario: An unbound credential asks

- **WHEN** a credential not bound to a worker machine sends a probe request
- **THEN** it gets no answer

### Requirement: H1 The job history is bounded

The job history SHALL drop a finished job's record once it ended 30 days ago, and the oldest
finished records beyond 5000, but SHALL NOT drop a record that is not terminal, one that ended
within PoisonMemory, or a refused submit's record while its sweep window is open. A write of the
history that fails part way SHALL NOT leave its partial copy on disk. Why and since when a queued job waits SHALL
NOT get the history rewritten more than every 30 seconds; every other change SHALL be written at once.

- Verify: test TestExpireHistoryBoundsTheJobHistory
- Verify: test TestStorePersistRemovesItsPartialCopyOnFailure
- Verify: test TestStorePut_AWaitingJobDoesNotRewriteTheHistoryEachTime
- Verify: test TestStorePut_EveryOtherChangeIsWrittenAtOnce
- Verify: test TestStorePut_AFailedWriteIsTriedAgain
- Implementation: internal/dispatch/history.go
- Implementation: internal/dispatch/store.go
- Implementation: internal/dispatch/retention.go
- Test-source: internal/dispatch/history_test.go
- Test-source: internal/dispatch/store_test.go

#### Scenario: A control plane that ran jobs for months

- **WHEN** the reconcile sweep finds succeeded jobs that ended 40 days ago and a job still running for 60
- **THEN** the old succeeded records are gone from jobs.json and the running one stays

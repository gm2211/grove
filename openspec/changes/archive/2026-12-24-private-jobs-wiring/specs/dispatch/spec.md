## MODIFIED Requirements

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

### Requirement: L4 A snooze never fails a job

A job queued only because its pool's workers are snoozed SHALL NOT be failed for it, and SHALL run
once the snooze ends. A job whose only workers an operator paused SHALL fail fast.

- Formal: quint spec/quint/dispatch.qnt neverFailedForSnooze main=dispatchFixed
- Formal: quint spec/quint/dispatch.qnt neverFailedForSnooze main=dispatchBuggy expect=fails
- Formal: quint spec/quint/dispatch.qnt neverLost main=dispatchFixed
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

### Requirement: S2 Attempt accounting is fair

Evictions SHALL NOT count against a job, quarantine SHALL need losses on two machines, and a job
SHALL get at most three counted attempts.

- Formal: quint spec/quint/attempts.qnt accounting main=attemptsRetry
- Formal: quint spec/quint/attempts.qnt accounting main=attemptsNoRetry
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

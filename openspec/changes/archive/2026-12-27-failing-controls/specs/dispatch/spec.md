## MODIFIED Requirements

### Requirement: S2 Attempt accounting is fair

Evictions SHALL NOT count against a job, quarantine SHALL need losses on two machines, and a job
SHALL get at most three counted attempts.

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

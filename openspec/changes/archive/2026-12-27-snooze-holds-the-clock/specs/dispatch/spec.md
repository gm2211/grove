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

### Requirement: L4 A snooze never fails a job

A job queued only because its pool's workers are snoozed SHALL NOT be failed for it, and SHALL run
once the snooze ends. A job whose only workers an operator paused SHALL fail fast.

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

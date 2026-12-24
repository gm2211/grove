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

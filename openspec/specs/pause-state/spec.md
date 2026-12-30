# pause-state Specification

## Purpose

Orchard keeps one pause bit per worker and grove records every reason for it (snooze, health,
operator). Every writer holds the worker's lock from reading Orchard to its last write, and a
lapsing snooze is cleared only after Orchard accepts the resume. Property IDs are those of
spec/README.md.

## Requirements

### Requirement: S1 A snoozed Mac does no work

While a snooze is active on a worker, the worker SHALL be paused in Orchard, whatever resume, pause,
health or expiry request races the snooze.

- Invariant: yes
- Formal: quint spec/quint/snooze.qnt snoozedMeansPaused main=snoozeAll
- Formal: quint spec/quint/snooze.qnt snoozedMeansPaused main=snoozeAllBefore expect=fails
- Formal: quint spec/quint/snooze.qnt snoozedMeansPaused main=snoozeMBT
- Verify: test TestS1_WritersHoldTheWorkersLock
- Verify: test TestSnoozeConformsToModel
- Implementation: internal/snooze/snooze.go
- Implementation: internal/snooze/lock.go
- Implementation: internal/server/handlers_snooze.go
- Test-source: internal/conformance/snooze_test.go
- Test-source: internal/conformance/snooze_mbt_test.go

#### Scenario: A resume races a snooze

- **WHEN** an operator's resume and an owner's snooze reach the same worker at once
- **THEN** the worker ends paused in Orchard with the snooze recorded

### Requirement: L1 A resumed Mac works again

A worker an operator resumed SHALL work again once any snooze on it lapses, unless someone pauses it
again.

- Formal: quint spec/quint/snooze.qnt eventuallyWorkingAfterResume temporal main=snoozeResume
- Formal: quint spec/quint/snooze.qnt eventuallyWorkingAfterResume temporal main=snoozeResumeBefore expect=fails
- Verify: test TestSnoozeConformsToModel
- Implementation: internal/snooze/snooze.go
- Test-source: internal/conformance/snooze_mbt_test.go

#### Scenario: Resume during a snooze

- **WHEN** an operator resumes a worker whose snooze then lapses
- **THEN** the worker is unpaused and no pause is left without a reason

### Requirement: L2 The pause bit matches the recorded reasons

Once requests stop, Orchard's pause bit SHALL be set exactly when a recorded reason exists, even
when Orchard refuses one resume.

- Formal: quint spec/quint/snooze.qnt eventuallyConsistent temporal main=snoozeAll
- Formal: quint spec/quint/snooze.qnt eventuallyConsistent temporal main=snoozeAllBefore expect=fails
- Formal: quint spec/quint/snooze.qnt eventuallyConsistent temporal main=snoozeExpiryFailsBefore expect=fails
- Formal: quint spec/quint/snooze.qnt eventuallyConsistent temporal main=snoozeMBT
- Formal: quint spec/quint/snooze.qnt eventuallyConsistent temporal main=snoozeMBTFresh
- Verify: test TestL2_FailedResumeAfterSnoozeIsRetried
- Verify: test TestSnoozeConformsToModel
- Implementation: internal/snooze/snooze.go
- Implementation: internal/health/health.go
- Test-source: internal/conformance/snooze_test.go
- Test-source: internal/conformance/snooze_mbt_test.go

#### Scenario: Orchard refuses the resume after a snooze

- **WHEN** a snooze lapses and Orchard refuses the resume once
- **THEN** the lapsed snooze stays recorded and the resume is retried until the bit and the reasons
  agree

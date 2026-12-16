# Pausing, snoozing and resuming a worker

## Purpose

Orchard keeps one pause bit per worker; grove records every reason for it (snooze, health,
operator). Every writer holds the worker's lock from reading Orchard to its last write, and a
lapsing snooze is cleared only after Orchard accepts the resume.

## Requirements

### Requirement: S1 snoozed-mac-does-no-work

Grove SHALL ensure that a snoozed Mac does no work; while a snooze is active, the worker is
paused in Orchard.

#### Scenario: Resume races snooze

- **WHEN** a resume overlaps an active snooze
- **THEN** Orchard keeps the worker paused

S1. Attacker C (a resume racing a snooze). Failed before v0.1.28: TLC found a counterexample in
8 steps. Exhaustive TLC check in spec/check.sh; Go test TestS1_WritersHoldTheWorkersLock;
TestSnoozeConformsToModel replays 1,000 sampled model traces against the real code.

- Formal: quint spec/quint/snooze.qnt snoozedMeansPaused invariant main=snoozeAll
- Formal: quint spec/quint/snooze.qnt snoozedMeansPaused invariant main=snoozeAllBefore expect=fails
- Formal: quint spec/quint/snooze.qnt snoozedMeansPaused invariant main=snoozeMBT
- Formal: quint spec/quint/snooze.qnt snoozedMeansPaused main=snoozeAll mode=simulate max-steps=20 samples=2000 seed=1
- Implementation: internal/server/handlers_snooze.go
- Test-source: internal/conformance/snooze_mbt_test.go
- Test-source: internal/conformance/snooze_test.go
- Verify: test TestS1_WritersHoldTheWorkersLock
- Verify: test TestSnoozeConformsToModel

### Requirement: L1 resumed-mac-works-again

Grove SHALL ensure that a worker an operator resumed works again once any snooze on it lapses,
unless someone pauses it again.

#### Scenario: Snooze expires

- **WHEN** a resumed worker's last snooze expires with no other pause reason
- **THEN** the worker eventually accepts work

L1. Temporal property (eventuallyWorkingAfterResume in snooze.qnt), checked by TLC in
spec/check.sh. Failed before v0.1.28.

- Formal: quint spec/quint/snooze.qnt eventuallyWorkingAfterResume temporal main=snoozeResume
- Formal: quint spec/quint/snooze.qnt eventuallyWorkingAfterResume temporal main=snoozeResumeBefore expect=fails
- Implementation: internal/server/handlers_snooze.go
- Test-source: internal/conformance/snooze_mbt_test.go
- Verify: test TestSnoozeConformsToModel

### Requirement: L2 pause-bit-matches-reasons

Grove SHALL ensure that, once requests stop, Orchard's pause bit is set exactly when a recorded
reason exists, even when Orchard refuses one resume.

#### Scenario: Resume fails once

- **WHEN** Orchard rejects the first resume after expiry
- **THEN** Grove retries until the pause bit clears

L2. Temporal property (eventuallyConsistent in snooze.qnt), checked by TLC in spec/check.sh.
Failed before v0.1.28 three ways; Go tests TestL2_FailedResumeAfterSnoozeIsRetried and
TestSnoozeConformsToModel.

- Formal: quint spec/quint/snooze.qnt eventuallyConsistent temporal main=snoozeAll
- Formal: quint spec/quint/snooze.qnt eventuallyConsistent temporal main=snoozeAllBefore expect=fails
- Formal: quint spec/quint/snooze.qnt eventuallyConsistent temporal main=snoozeExpiryFailsBefore expect=fails
- Formal: quint spec/quint/snooze.qnt eventuallyConsistent temporal main=snoozeMBT
- Formal: quint spec/quint/snooze.qnt eventuallyConsistent temporal main=snoozeMBTFresh
- Implementation: internal/server/handlers_snooze.go
- Test-source: internal/conformance/snooze_test.go
- Verify: test TestL2_FailedResumeAfterSnoozeIsRetried

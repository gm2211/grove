## MODIFIED Requirements

### Requirement: F1 Each worker is proven to run jobs

The control plane SHALL run its own test job on every worker that should have VMs, soon after the
worker reports a new grove version and every six hours, and SHALL list a worker where it has not run
for 30 minutes as a problem until it does. Only the worker's own failures SHALL count, and offline,
paused and snoozed workers SHALL be left alone. For 20 minutes after an update, a worker whose VMs are
not up yet SHALL count as still being checked, never as failing because of the update.

- Verify: test TestWatch_ChecksAfterAnUpdateAndOnSchedule
- Verify: test TestWatch_AnUpdateThatLeavesNoVMIsAProblemUntilAJobRuns
- Verify: test TestWatch_OnlyTheWorkersOwnFailuresCount
- Verify: test TestWatch_LeavesOfflineAndPausedWorkersAlone
- Verify: test TestWatch_ProofTellsAnUpdatesFailuresFromOlderOnes
- Verify: test TestWatch_VMsStillBootingAfterAnUpdateProveNothing
- Verify: test TestWatch_BootingExcusesOnlyVMsThatAreNotUpAndNotForLong
- Implementation: internal/nomadprobe/watch.go
- Test-source: internal/nomadprobe/watch_test.go

#### Scenario: A test the control plane could not run

- **WHEN** the control plane fails to run its test job for a reason that is not the worker's
- **THEN** the worker is not listed as a problem for it

#### Scenario: An update rebuilds the worker's VMs

- **WHEN** the test finds no VM up minutes after a worker's update, and the VMs come up soon after
- **THEN** the rollout keeps waiting for the worker, and passes it once a test job has run

## MODIFIED Requirements

### Requirement: F6 A changed spec waits for the job

A shared pool's VM that no longer matches fleet.yaml, or is no longer wanted, while it runs a job
SHALL be drained and kept until it is idle, for no longer than the drain's deadline and the job's
time to stop, and a node drained for this SHALL take jobs again once its VM is wanted and matches
again. A VM deleted for safety, or of a worker grove no longer sees, SHALL NOT wait. A VM SHALL
count as running a job from the moment Nomad places one on it, while the job is still being set up,
until Nomad is told to stop a job that never started.

- Formal: none (one decision per tick over what Orchard and Nomad report, the drain mark kept in Nomad; pinned by the replace tests)
- Verify: test TestReplace_ABusyVMWaitsForItsJob
- Verify: test TestVMLoads_DownNodeWithLiveAllocIsBusy
- Verify: test TestReplace_WaitIsBounded
- Verify: test TestReplace_RevertedSpecMakesTheNodeEligibleAgain
- Verify: test TestReplace_ARemovedVMWaitsForItsJob
- Verify: test TestReplace_ARemovedVMsWaitIsBounded
- Verify: test TestReplace_AResumedWorkersWaitingVMTakesJobsAgain
- Verify: test TestReplace_AVMOfAHiddenWorkerOrAnUnsafeOneGoesAtOnce
- Verify: test TestSnooze_DrainIsMarkedSoItCanBeUndone
- Verify: test TestDrainNodeToReplace_MarksTheDrain
- Verify: test TestPrintPlan_ShowsVMsWaitingForTheirJobs
- Verify: test TestFleetReconcileStatus_ListsWaitingVMs
- Implementation: internal/fleet/replace.go
- Implementation: internal/nomad/nodes.go
- Implementation: internal/fleet/autoscale.go
- Implementation: internal/cli/fleet.go
- Implementation: internal/server/handlers_fleet_reconcile.go
- Implementation: internal/server/handlers_snooze.go
- Test-source: internal/fleet/replace_test.go
- Test-source: internal/cli/fleet_wait_test.go
- Test-source: internal/server/fleet_wait_test.go
- Test-source: internal/nomad/client_test.go
- Test-source: internal/nomad/vmloads_test.go

#### Scenario: A new image while a job runs

- **WHEN** a pool's image changes while one of its VMs runs a job
- **THEN** that VM is drained and replaced only once the job is done

#### Scenario: A Mac is snoozed while a job runs

- **WHEN** a worker is snoozed while one of its VMs runs a job
- **THEN** that VM is removed only once the job is done

#### Scenario: A job still being set up

- **WHEN** Nomad has placed a job on a VM and it has not started yet
- **THEN** the VM is not taken for idle

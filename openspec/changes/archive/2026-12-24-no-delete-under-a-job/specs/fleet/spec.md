## MODIFIED Requirements

### Requirement: L7 A VM is drained before it is recycled

A VM reaching its TTL SHALL be drained before Orchard recycles it, so no job lands on a dying VM,
and the pool SHALL get a replacement. This holds while DrainNode fails on fewer than four ticks in a
row. Where grove can tell which VMs are busy, it SHALL replace a VM once idle, starting the drain's
deadline (or half the TTL, if shorter) before the TTL, so that the TTL cuts off no job that fits in
that time.

- Formal: quint spec/quint/fleet.qnt noJobOnRecyclingVM main=fleetTTL
- Formal: quint spec/quint/fleet.qnt noJobOnRecyclingVM main=fleetTTLDrainDown expect=fails
- Formal: quint spec/quint/fleet.qnt drainedBeforeRecycle main=fleetTTL
- Formal: quint spec/quint/fleet.qnt drainedBeforeRecycle main=fleetTTLDrainDown expect=fails
- Formal: quint spec/quint/fleet.qnt noJobOnRecyclingVM main=fleetTTLBackstop
- Formal: quint spec/quint/fleet.qnt drainedBeforeRecycle main=fleetTTLBackstop
- Formal: quint spec/quint/fleet.qnt noJobCutByTTL main=fleetTTL
- Formal: quint spec/quint/fleet.qnt noJobCutByTTL main=fleetTTLOnly expect=fails
- Formal: quint spec/quint/fleet.qnt alwaysComesBack temporal main=fleetTTL
- Formal: quint spec/quint/fleet.qnt alwaysComesBack temporal main=fleetNoRecreate expect=fails
- Verify: test TestRollCall_DrainsAVMAheadOfItsTTL
- Verify: test TestReplace_AVMNearItsTTLIsReplacedOnceIdle
- Verify: test TestReplace_AShortTTLIsReplacedAtHalfItsLife
- Verify: test TestReplace_TTLIsLeftToOrchardWhenBusyVMsCantBeTold
- Implementation: internal/fleet/rollcall.go
- Implementation: internal/fleet/replace.go
- Test-source: internal/fleet/rollcall_test.go
- Test-source: internal/fleet/replace_test.go

#### Scenario: Drain fails four ticks in a row

- **WHEN** DrainNode fails on four consecutive ticks before the TTL
- **THEN** the model shows a job on a recycling VM, so three is the tolerated bound


### Requirement: L10 A broken VM is rebuilt

A failed or boot-looping VM, or a not-joined VM its worker asked to rebuild, SHALL be rebuilt, once
and only while idle.

- Formal: quint spec/quint/fleet.qnt unhealthyIsRebuilt temporal main=fleetTTL
- Formal: quint spec/quint/fleet.qnt unhealthyIsRebuilt temporal main=fleetNoRebuild expect=fails
- Verify: test TestPlan_BootLoopingVM_Rebuilt
- Verify: test TestPlan_FailedVM_RebuiltAfterRetryWait
- Verify: test TestPlan_RebuildsANotJoinedVMItsWorkerAskedAboutOnce
- Implementation: internal/fleet/reconcile.go
- Implementation: internal/fleet/rejoin.go
- Test-source: internal/fleet/reconcile_test.go
- Test-source: internal/fleet/rejoin_test.go

#### Scenario: A boot-looping VM

- **WHEN** a VM keeps restarting
- **THEN** the next Plan deletes and recreates it


### Requirement: F6 A changed spec waits for the job

A shared pool's VM that no longer matches fleet.yaml, or is no longer wanted, while it runs a job
SHALL be drained and kept until it is idle, for no longer than the drain's deadline and the job's
time to stop, and a node drained for this SHALL take jobs again once its VM is wanted and matches
again. A VM deleted for safety, or of a worker grove no longer sees, SHALL NOT wait.

- Formal: none (one decision per tick over what Orchard and Nomad report, the drain mark kept in Nomad; pinned by the replace tests)
- Verify: test TestReplace_ABusyVMWaitsForItsJob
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
- Implementation: internal/cli/fleet.go
- Implementation: internal/server/handlers_fleet_reconcile.go
- Implementation: internal/server/handlers_snooze.go
- Test-source: internal/fleet/replace_test.go
- Test-source: internal/cli/fleet_wait_test.go
- Test-source: internal/server/fleet_wait_test.go
- Test-source: internal/nomad/client_test.go

#### Scenario: A new image while a job runs

- **WHEN** a pool's image changes while one of its VMs runs a job
- **THEN** that VM is drained and replaced only once the job is done

#### Scenario: A Mac is snoozed while a job runs

- **WHEN** a worker is snoozed while one of its VMs runs a job
- **THEN** that VM is removed only once the job is done

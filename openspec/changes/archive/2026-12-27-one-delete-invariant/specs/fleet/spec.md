## ADDED Requirements

### Requirement: F7 No VM is deleted under a job

No VM SHALL be deleted while an allocation on it is pending or running, whatever asks for the
delete: a changed spec, a paused or snoozed Mac, a smaller perWorker, a changed selector, a removed
pool, the TTL, the autoscaler, a recycle or a rebuild. The only exceptions SHALL be named: a delete
for safety, a removed or cut-off Mac (the emergency cutoff), a drain whose deadline has passed (or a
node Nomad gave up on), a VM Orchard does not run, a sealed VM after its one job, an operator's own
`grove vm delete`, and a one-off run that says it could not tell which VMs are busy. Every delete
SHALL go through one function that takes the busy view or the exception, and a lint rule SHALL
refuse any other call to Orchard's delete. A delete with no exception of a VM Nomad still reports a
live allocation on SHALL be logged as an error and listed as a fleet problem.

- Formal: quint spec/quint/fleet.qnt noDeleteUnderJob main=vmDeleteFixed
- Formal: quint spec/quint/fleet.qnt noDeleteUnderJob main=vmDeletePendingIdle expect=fails
- Formal: quint spec/quint/fleet.qnt noDeleteUnderJob main=vmDeleteNoGuardSpec expect=fails
- Formal: quint spec/quint/fleet.qnt noDeleteUnderJob main=vmDeleteNoGuardPause expect=fails
- Formal: quint spec/quint/fleet.qnt noDeleteUnderJob main=vmDeleteNoGuardShrink expect=fails
- Formal: quint spec/quint/fleet.qnt noDeleteUnderJob main=vmDeleteNoGuardSelector expect=fails
- Formal: quint spec/quint/fleet.qnt noDeleteUnderJob main=vmDeleteNoGuardRemoval expect=fails
- Formal: quint spec/quint/fleet.qnt noDeleteUnderJob main=vmDeleteNoGuardTTL expect=fails
- Formal: quint spec/quint/fleet.qnt noDeleteUnderJob main=vmDeleteNoGuardAutoscale expect=fails
- Verify: test TestF7_NoTriggerDeletesABusyVM
- Verify: test TestRemoveVM_OnlyAnIdleVMGoesWithoutAnException
- Verify: test TestRemoveVM_NamedExceptionsDeleteABusyVM
- Verify: test TestRemoveVM_TripwireFiresWhenNomadStillHasAJob
- Verify: test TestApply_ARefusedDeleteKeepsTheVMAndSkipsItsReplacement
- Verify: test TestLintRule_ForbidsDeleteVMOutsideRemoveVM
- Verify: test TestContract_VMLoadsAndRunningVMs
- Verify: test TestContract_ListNodeSummaries
- Verify: test TestContract_FieldsBusyDetectionReadsExist
- Verify: test TestContract_FixturesMatchAPIStructs
- Verify: test TestContract_NodeStatusHasNoAllocations
- Verify: test TestContract_LiveAllocsCountsJobsOnTheVMsNodes
- Verify: test TestContract_ListVMs
- Verify: test TestContract_FieldsFleetReadsExist
- Verify: test TestContract_FixtureMatchesV1VM
- Verify: test TestContract_ShutdownScriptReadsNoFieldNomadOmits
- Implementation: internal/fleet/vmdelete.go
- Implementation: internal/fleet/reconcile.go
- Implementation: internal/fleet/replace.go
- Implementation: internal/fleet/rollcall.go
- Implementation: internal/nomad/nodes.go
- Implementation: internal/health/health.go
- Implementation: internal/sandbox/macos.go
- Implementation: internal/server/handlers_vms.go
- Implementation: internal/server/handlers_cutoff.go
- Implementation: internal/server/handlers_keychain.go
- Implementation: internal/server/handlers_fleet.go
- Implementation: internal/cli/vm.go
- Implementation: internal/cli/fleet.go
- Implementation: internal/lintrules/testdata/forbidden/forbidden.go
- Implementation: internal/lintrules/testdata/allowed/allowed.go
- Test-source: internal/fleet/vmdelete_test.go
- Test-source: internal/fleet/contract_test.go
- Test-source: internal/nomad/contract_test.go
- Test-source: internal/orchard/contract_test.go
- Test-source: internal/lintrules/lintrules_test.go

#### Scenario: Any trigger, a job still running

- **WHEN** a VM's spec changes, its Mac is paused, its pool shrinks, changes selector or is removed, or its TTL nears, while a job runs on it
- **THEN** the VM is drained and deleted only once Nomad reports it idle

#### Scenario: A new delete path

- **WHEN** code calls an Orchard client's DeleteVM anywhere but fleet.RemoveVM
- **THEN** golangci-lint fails

#### Scenario: The busy view is wrong

- **WHEN** a VM taken for idle is deleted while Nomad still reports a pending or running allocation on it
- **THEN** grove logs an error and lists a deleted-under-job problem on the fleet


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
again. A VM deleted for safety, or of a worker grove no longer sees, SHALL NOT wait. A VM SHALL
count as running a job from the moment Nomad places one on it, while the job is still being set up,
until Nomad is told to stop a job that never started.

- Formal: quint spec/quint/fleet.qnt noDeleteUnderJob main=vmDeleteFixed
- Formal: quint spec/quint/fleet.qnt noDeleteUnderJob main=vmDeleteNoGuardSpec expect=fails
- Formal: quint spec/quint/fleet.qnt noDeleteUnderJob main=vmDeletePendingIdle expect=fails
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

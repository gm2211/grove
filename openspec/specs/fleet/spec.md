# fleet Specification

## Purpose

The reconciler keeps Orchard's VMs matching fleet.yaml, never takes a VM from under a job, replaces
a VM before its TTL recycles it and rebuilds VMs that fail.

## Requirements

### Requirement: L6 Reconcile converges

From any fleet, one Plan and Apply SHALL converge: the next Plan is empty and stays empty, and every
VM left runs on an online, unpaused worker its pool's selector matches and that can get the pool's
image.

- Formal: none (property test over 500 random fleets against the real reconciler)
- Verify: test TestL6_ReconcilerConvergesWithoutFlapping
- Implementation: internal/fleet/reconcile.go
- Test-source: internal/fleet/convergence_test.go

#### Scenario: A random fleet

- **WHEN** Plan and Apply run once on an arbitrary fleet
- **THEN** the next Plan has no creates and no deletes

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

### Requirement: F8 A VM that outgrew its disk is rebuilt when idle

A shared VM whose worker's broker reports that it has grown on the worker Mac's disk by at least its
pool's `recycleDiskGiB` GB since its first reading taken 15 minutes or more after it started (40 GB
for a macOS pool by default, off for Linux unless set) SHALL be rebuilt by Plan, only while idle and
never while the tick can't tell; a VM SHALL never be rebuilt for its size alone; the report SHALL
carry VM names and whole GB only, read strictly.

- Formal: none (one threshold per VM per tick over what the worker reported, with the same idle rule as L10; pinned by the tests)
- Verify: test TestPlan_RebuildsAnIdleVMThatOutgrewItsDisk
- Verify: test TestRecycleDiskGiB_DefaultsToMacOSOnly
- Verify: test TestTartSourcesDiskGB
- Verify: test TestGroveReportCarriesVMDisks
- Implementation: internal/fleet/vmdisk.go
- Implementation: internal/fleet/types.go
- Implementation: internal/fleet/reconcile.go
- Implementation: internal/broker/source.go
- Implementation: internal/server/handlers_update.go
- Implementation: internal/cli/broker.go
- Implementation: internal/cli/serve.go
- Test-source: internal/fleet/vmdisk_test.go
- Test-source: internal/broker/source_test.go
- Test-source: internal/server/vm_disks_report_test.go

#### Scenario: A macOS VM grows through a day of jobs

- **WHEN** the Studio's macOS VM has grown from 30 GB to 85 GB and its job ends
- **THEN** the next Plan deletes and recreates it, and a fresh VM gives the disk back

#### Scenario: A fresh VM of a large image

- **WHEN** a rebuilt VM keeps its name, its worker still reports its predecessor's size, and the fresh
  VM itself starts at 75 GB because Tart counts the blocks it shares with its image
- **THEN** Plan leaves it alone until it has grown by the pool's limit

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

### Requirement: F1 Each worker is proven to run jobs

The control plane SHALL run its own test job on every worker that should have VMs, soon after the
worker reports a new grove version and every six hours, and SHALL list a worker where it has not run
for 30 minutes as a problem until it does. Only the worker's own failures SHALL count, and offline,
paused and snoozed workers SHALL be left alone.

- Formal: none (a schedule over the clock and the prober's answers, with no model yet; pinned by nomadprobe's Watch tests)
- Verify: test TestWatch_ChecksAfterAnUpdateAndOnSchedule
- Verify: test TestWatch_AnUpdateThatLeavesNoVMIsAProblemUntilAJobRuns
- Verify: test TestWatch_OnlyTheWorkersOwnFailuresCount
- Verify: test TestWatch_LeavesOfflineAndPausedWorkersAlone
- Verify: test TestWatch_ProofTellsAnUpdatesFailuresFromOlderOnes
- Implementation: internal/nomadprobe/watch.go
- Test-source: internal/nomadprobe/watch_test.go

#### Scenario: A test the control plane could not run

- **WHEN** the control plane fails to run its test job for a reason that is not the worker's
- **THEN** the worker is not listed as a problem for it

### Requirement: F2 Updates go one worker at a time

A new grove version SHALL go to one worker first, then to the others one at a time, then to GPU
nodes and the control plane, each step waiting until the control plane's test job has run on the
worker before it. The order SHALL only hold an update back: a machine still installs only the latest
verified release.

- Formal: none (an ordering over observed versions and probe results, with no model yet; pinned by internal/rollout's tests)
- Verify: test TestOneWorkerThenTheRestThenTheControlPlane
- Verify: test TestAVersionThatBreaksTheFirstWorkerGoesNoFurther
- Verify: test TestAWorkerBrokenBeforeProvesNothing
- Verify: test TestWorkersThatCannotTakeTheirTurn
- Verify: test TestAFleetThatIsAwayAtStartIsNotThrough
- Implementation: internal/rollout/rollout.go
- Test-source: internal/rollout/rollout_test.go

#### Scenario: A version that breaks the first worker

- **WHEN** the first worker stops running the test job after its update
- **THEN** no other machine is asked to update

### Requirement: F2b The rollout says where a release is

`GET /fleet/rollout` SHALL say, to any principal that may read the fleet, which release the
rollout is moving, each worker's place in the order (current, checking, updating, queued, slow,
failing, unproven, went back, manual, unreported, away), what it waits for, the machine and reason
that stopped it, and the control plane's own place last. It SHALL carry only versions, machine
names, states and times, never a credential, and reading it SHALL change nothing.

- Formal: none (a read-only view of the rollout's last tick, with no model yet; pinned by its tests)
- Verify: test TestStatusFollowsTheOrder
- Verify: test TestStatusNamesTheStop
- Verify: test TestStatusNamesWorkersOutOfTheOrder
- Verify: test TestStatusUnprovenIsNotAStop
- Verify: test TestFleetRollout
- Implementation: internal/rollout/rollout.go
- Implementation: internal/server/handlers_rollout.go
- Test-source: internal/rollout/status_test.go
- Test-source: internal/server/handlers_rollout_test.go

#### Scenario: A release that broke a worker

- **WHEN** a worker on the new release runs no job, or went back from it
- **THEN** the status names that release, that worker and the reason, and lists the rest as queued

### Requirement: F3 A worker goes back to what worked

A worker on which no job has run for 30 minutes since an update SHALL go back by itself to the last
grove it ran jobs on, and that version's setup files with it, in one step, only to this machine's own
copy whose digest still matches, and only while idle. The version it left SHALL be installed on no
other machine by the rollout, and not again on this one. The control plane SHALL say only whether
its test job runs there, never which version to run. A worker that could not reach the control plane
in that window SHALL NOT go back, since its test job would fail on any version.

- Formal: none (one decision over a recorded copy and the control plane's answer, with no model yet; pinned by install.GoBack's, the worker guard's and internal/rollout's tests)
- Verify: test TestGoBack_OneStepToTheRecordedCopy
- Verify: test TestAVersionAWorkerWentBackFromIsOver
- Verify: test TestRollout_EachWorkerHearsItsOwnTurn
- Verify: test TestWorkerGuard_ANetworkOutageIsNotTheReleasesFault
- Implementation: internal/install/serverguard.go
- Implementation: internal/cli/worker_guard.go
- Implementation: internal/cli/self_update.go
- Implementation: internal/cli/self_update_loop.go
- Implementation: internal/cli/serve.go
- Implementation: internal/cli/broker.go
- Implementation: internal/server/handlers_update.go
- Implementation: internal/rollout/rollout.go
- Test-source: internal/install/serverguard_test.go
- Test-source: internal/cli/worker_guard_test.go
- Test-source: internal/rollout/rollout_test.go
- Test-source: internal/server/handlers_update_test.go

#### Scenario: An update after which no job runs

- **WHEN** 30 minutes pass after an update with no job run on the worker
- **THEN** the worker reinstalls its recorded earlier copy, and the rollout offers the version it left to no machine

### Requirement: F4 Going back stops at the oldest safe version

No machine SHALL go back by itself to a grove older than the oldest one named by the release it
leaves, so going back never reopens a hole that a release closed and said so. The bound SHALL be
compiled into the release; the control plane SHALL have no say in it. A machine held at the bound
SHALL be reported as a problem.

- Formal: none (one comparison against a constant compiled into the release; pinned by the go-back tests)
- Verify: test TestGoingBack_StopsAtTheOldestSafeVersion
- Implementation: internal/install/serverguard.go
- Implementation: internal/install/serverguard.sh
- Implementation: internal/cli/worker_guard.go
- Implementation: internal/cli/preflight.go
- Implementation: internal/fleet/problems.go
- Implementation: internal/server/handlers_fleet.go
- Implementation: internal/server/handlers_update.go
- Implementation: ui/src/api/types.ts
- Implementation: ui/src/components/StuckVMs.tsx
- Test-source: internal/install/serverguard_test.go
- Test-source: internal/server/handlers_update_test.go

#### Scenario: The previous grove is older than the oldest safe version

- **WHEN** a machine would go back to a grove older than the oldest safe version its release names
- **THEN** it stays where it is and the fleet reports it

### Requirement: F5 The owner signs an unusual rollback

A worker SHALL go below the oldest safe version, or back on request, only on an order signed by a
key its own user trusted on that worker, made with someone present at the key, naming that worker,
within its life of at most 24 hours, and not followed there before. No control plane SHALL be able
to make or change one, and the release it names SHALL still carry grove's build provenance. The
private key is never grove's to hold.

- Formal: none (a signature check and a once-only record, with no state worth a model; pinned by ownerkey's and the worker guard's tests)
- Verify: test TestVerify_OnlyTheOwnersOwnWords
- Verify: test TestVerifySignature_ReadsWhatSSHKeygenWrites
- Verify: test TestLoadKeys
- Verify: test TestOwnerOrder_ReachesOnlyTheWorkersItNames
- Implementation: internal/ownerkey/ownerkey.go
- Implementation: internal/cli/owner.go
- Implementation: internal/cli/worker_guard.go
- Implementation: internal/cli/self_update_loop.go
- Implementation: internal/server/handlers_owner_order.go
- Implementation: internal/server/handlers_broker.go
- Implementation: internal/apiclient/apiclient.go
- Test-source: internal/ownerkey/ownerkey_test.go
- Test-source: internal/cli/owner_test.go
- Test-source: internal/server/handlers_owner_order_test.go

#### Scenario: An order signed by a key the worker never trusted

- **WHEN** a worker gets a go-back order signed by a key not in its user's trusted keys
- **THEN** it ignores the order and stays on its version

### Requirement: F9 grove holds back from an overloaded Mac

While a worker's Mac has been overloaded for two minutes, by its own broker's report of its load, swap
and memory pressure, a shared pool SHALL get no new VM and no new job there, its idle VMs there SHALL
be removed and a busy one SHALL be kept until its job is done. The Mac SHALL take jobs again by itself
once it has been calm for ten minutes, or longer, up to a limit, when it keeps being overloaded. The
pool's jobs SHALL run on its other workers or wait, naming the reason, and SHALL still end. A worker
that reports nothing SHALL NOT be held back, nor SHALL one held back count as failing its test job.

- Formal: none (a debounce over reported numbers, feeding the wait that F6 pins; no model yet; pinned by the host load tests)
- Verify: test TestHostLoad_WhatCountsAsOverloaded
- Verify: test TestHostLoads_BacksOffAndComesBackWithoutFlapping
- Verify: test TestHostLoads_AWorkerThatSaysNothingIsNotHeldBack
- Verify: test TestPlan_HoldsBackFromAnOverloadedMac
- Verify: test TestPlan_ScalesUpBesideAnOverloadedMac
- Verify: test TestPlan_EveryMacOverloadedIsNotUnmatched
- Verify: test TestPoolHealth_WaitReasonNamesAnOverloadedMac
- Verify: test TestOverload_JobsWaitButNotForever
- Verify: test TestParseHostLoad_ReadsSysctl
- Verify: test TestBrokerSyncReportsTheHostLoad
- Verify: test TestFleet_ShowsAnOverloadedWorker
- Verify: test TestWorkersWithVMs_AnOverloadedOneIsLeftAlone
- Implementation: internal/fleet/hostload.go
- Implementation: internal/fleet/reconcile.go
- Implementation: internal/fleet/poolhealth.go
- Implementation: internal/fleet/problems.go
- Implementation: internal/install/hostload.go
- Implementation: internal/dispatch/service.go
- Implementation: internal/server/server.go
- Implementation: internal/server/handlers_broker.go
- Implementation: internal/server/handlers_fleet.go
- Implementation: internal/server/handlers_update.go
- Implementation: internal/cli/broker.go
- Implementation: internal/cli/serve.go
- Implementation: ui/src/api/types.ts
- Implementation: ui/src/components/StatusPill.tsx
- Implementation: ui/src/components/StuckVMs.tsx
- Implementation: ui/src/lib/fleetModel.ts
- Implementation: ui/src/pages/Map.tsx
- Test-source: internal/fleet/hostload_test.go
- Test-source: internal/install/hostload_test.go
- Test-source: internal/dispatch/overload_wait_test.go
- Test-source: internal/server/broker_hostload_test.go
- Test-source: internal/cli/serve_overload_test.go

#### Scenario: A Mac swapping under other work

- **WHEN** a worker Mac reports load 50 on 10 cores and more swap than it has memory for two minutes
- **THEN** its idle shared VMs are removed, new jobs go to other workers or wait, and a running job finishes

#### Scenario: A short spike

- **WHEN** a worker Mac is overloaded for one minute
- **THEN** nothing changes

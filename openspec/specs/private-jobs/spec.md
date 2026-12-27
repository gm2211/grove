# private-jobs Specification

## Purpose

A private job runs a program (a local model server) on words only its caller may read, in an
offline VM of its own, and leaves nothing readable behind. Everything grove keeps or sends is
ciphertext under a key that lives only in memory and dies with the job (docs/PRIVATE-JOBS.md).

## Requirements

### Requirement: S26 A private job leaves no trace and sends nothing out

Under grove's rules, whatever the program in the VM does and whether or not the VM is lost, a
private job SHALL send nothing over the VM's network, SHALL hold its plaintext and key only in
memory while it runs, and once it is over no place SHALL hold its plaintext or its key.

- Formal: lean spec/lean/Grove/PrivateJob.lean Grove.PrivateJob.main_safe
- Verify: test TestS26_AdmitIsTheLeanAdmit
- Verify: test TestAdmitTakesOnlyAPrivateJobInAnOfflineFreshVM
- Verify: test TestKeysGiveEachKeyOutOnceAndForgetIt
- Verify: test TestKeysExpireWhatNobodyTook
- Verify: test TestKeysRefuseBadInputAndBoundMemory
- Verify: test TestDropForgetsWithoutHandingOver
- Verify: test TestSubmitPrivate_KeepsOnlyBookkeeping
- Verify: test TestSubmitPrivate_RefusesWhatAdmitRefuses
- Verify: test TestSubmitPrivate_DispatchFailureForgetsTheKey
- Verify: test TestCancelPrivate_ForgetsTheKey
- Verify: test TestPrivateTake_OnceToTheOperatorOnly
- Verify: test TestPrivateTake_OffWithoutAStore
- Verify: test TestRunPrivate_OnlyFramesLeaveAndNothingTouchesTheDisk
- Verify: test TestValidatePrivate_RefusesAnythingButAPrivateJob
- Verify: test TestGuestPrintsOnlyFramesAndDeletesItsInputs
- Verify: test TestGuestFailsQuietly
- Verify: test TestGuestRefusesARunDirOffTheRAMDisk
- Verify: test TestSandboxProfileDeniesNetworkAndWrites
- Implementation: internal/privatejob/privatejob.go
- Implementation: internal/privatejob/admit.go
- Implementation: internal/privatejob/keys.go
- Implementation: internal/privatejob/guest.go
- Implementation: internal/dispatch/private.go
- Implementation: internal/server/handlers_private.go
- Implementation: internal/sandbox/private.go
- Implementation: internal/cli/sandbox_private.go
- Implementation: internal/cli/private_guest.go
- Implementation: internal/cli/sandbox.go
- Implementation: internal/sandbox/sandbox.go
- Implementation: internal/sandbox/macos.go
- Implementation: internal/sandbox/bundle.go
- Implementation: internal/dispatch/dispatch.go
- Implementation: nomad/jobs/sandbox.nomad.hcl
- Test-source: internal/conformance/privatejob_test.go
- Test-source: internal/privatejob/privatejob_test.go
- Test-source: internal/privatejob/guest_test.go
- Test-source: internal/dispatch/private_test.go
- Test-source: internal/server/handlers_private_test.go
- Test-source: internal/sandbox/private_test.go

#### Scenario: A private job asks for env

- **WHEN** a private job is submitted with env, which grove would keep in the clear
- **THEN** it is refused with hasEnv

#### Scenario: A key is taken twice

- **WHEN** the runner takes a private job's key and anything asks for it again
- **THEN** the second ask gets nothing, and the key is no longer in memory

#### Scenario: Argos's own credential asks for a key

- **WHEN** a dispatch-scoped credential calls POST /private/take
- **THEN** it is refused, and only the operator token (the control plane's runner) gets the key, once

### Requirement: S27 Only sealed frames leave a private job's VM

The runner SHALL keep only frame lines (gpj1: then base64url) of a private job's output, so what
the program prints by itself never reaches Nomad's logs.

- Formal: lean spec/lean/Grove/PrivateJob.lean Grove.PrivateJob.kept_is_frame
- Verify: test TestS27_KeepOutputIsTheLeanKeepLine
- Verify: test TestKeepOutputDropsWhatAModelServerPrints
- Verify: test TestSealOpenRoundTrip
- Verify: test TestFrameHidesTheWordsAndTheirExactSize
- Verify: test TestOpenRefusesAnyOtherJobDirectionPositionOrKey
- Verify: test TestRunPrivate_OnlyFramesLeaveAndNothingTouchesTheDisk
- Verify: test TestGuestPrintsOnlyFramesAndDeletesItsInputs
- Implementation: internal/privatejob/privatejob.go
- Implementation: internal/sandbox/private.go
- Test-source: internal/conformance/privatejob_test.go
- Test-source: internal/privatejob/privatejob_test.go

#### Scenario: A model server prints the account number

- **WHEN** the program in the VM prints a line that is not a frame
- **THEN** the runner drops it

### Requirement: F6 An offline pool reaches no address

A pool with network: offline SHALL run its VMs on Softnet with the host and every IPv4 address
blocked for connections the guest opens, and a macOS guest's job user SHALL reach only its
loopback; a VM of an isolated pool SHALL count as drift in an offline pool.

- Formal: none (a fixed block list and pf rule, checked by the fleet tests; that Softnet enforces them is assumption P3 in docs/PRIVATE-JOBS.md)
- Verify: test TestPlan_OfflinePool_BlocksEveryAddress
- Verify: test TestSpecDrifted_IsolatedVMInAnOfflinePool
- Verify: test TestSpecValidate_Network
- Implementation: internal/fleet/isolation.go
- Implementation: internal/fleet/load.go
- Test-source: internal/fleet/isolation_test.go

#### Scenario: A model server phones home

- **WHEN** a program in an offline VM opens a connection to any address but the guest's loopback
- **THEN** Softnet refuses it outside the guest, and pf refuses it inside

### Requirement: F7 A private pool shares only its models, read-only

A pool's privateModels SHALL be accepted only on a network: offline macOS pool, with plain model
names and a server path inside the share, and its VMs SHALL share exactly /Users/Shared/grove-models,
read-only, so no home directory or other host file reaches a private job's guest. The Orchard controller
grove runs SHALL allow that folder, read-only, only when fleet.yaml has such a pool, and SHALL never be
started with that rule on an Orchard that does not know it. When a job keeps grove from reloading that
controller, grove SHALL look again within a minute, SHALL stop waiting for a moment without jobs after
half an hour, and SHALL never reload it while a job of an isolated or unknown pool is pending or running.
It SHALL find and reload the controller in the launchd domain it runs in, with or without a screen
session, and SHALL put back what was running when launchd refuses the new one.

- Formal: none (a fixed host path and validation, checked by the fleet and serve tests)
- Verify: test TestSpecValidate_PrivateModels
- Verify: test TestPlan_PrivateModelsShareIsReadOnlyAndFixed
- Verify: test TestPoolConfigs_PrivateModels
- Verify: test TestControlPlanePlan_ControllerPlistHostDirsForPrivateModels
- Verify: test TestHealOrchardController_AllowsThePrivatePoolsModelFolder
- Verify: test TestHealOrchardController_ReloadsInTheUserDomain
- Verify: test TestHealOrchardController_PutsBackWhatRanWhenLaunchdRefusesTheNewPlist
- Verify: test TestControlPlanePlan_ControllerPlistInTheUserDomain
- Verify: test TestControllerHealLoop_LooksAgainSoonWhileBusy
- Verify: test TestControllerHealGate_StopsWaitingForAQuietMoment
- Verify: test TestControllerUse
- Implementation: internal/fleet/types.go
- Implementation: internal/fleet/load.go
- Implementation: internal/fleet/reconcile.go
- Implementation: internal/install/orchardunit.go
- Implementation: internal/install/controlplane.go
- Implementation: internal/install/controllerheal.go
- Implementation: internal/install/render.go
- Implementation: internal/cli/serve_controller_heal.go
- Test-source: internal/fleet/privatemodels_test.go
- Test-source: internal/install/orchardunit_test.go
- Test-source: internal/install/controllerheal_test.go
- Test-source: internal/cli/serve_controller_heal_test.go

#### Scenario: privateModels on a shared pool

- **WHEN** fleet.yaml gives a shared or isolated pool privateModels
- **THEN** fleet.yaml does not load

#### Scenario: A private pool is the only pool that shares a folder

- **WHEN** fleet.yaml has a private pool and no hostXcode pool
- **THEN** the controller allows /Users/Shared/grove-models read-only, and no other folder

#### Scenario: The fleet is busy when a private pool is added

- **WHEN** a job is running each time grove would reload the controller
- **THEN** grove looks again every minute, and reloads it at the first look that finds no job, or after
  half an hour at the first one where every job runs in a shared pool

#### Scenario: The control plane's account has no screen session

- **WHEN** launchd runs the controller in user/<uid> and answers an error for gui/<uid>
- **THEN** grove still sees that its arguments differ, and reloads it in user/<uid> from a plist that names
  the Background session, without which launchd refuses to load it there

### Requirement: F8 A private VM goes only to a Mac that has the models

A pool with privateModels SHALL run only on workers labelled private-models=true. A worker Mac
SHALL carry that label, and offer a third VM slot for the private VM beside its shared ones, only
while /Users/Shared/grove-models held something when its worker started.

- Formal: none (a label comparison and a shell test of one folder; the tests drive the plan and the wrapper's own lines)
- Verify: test TestPlan_PrivatePoolRunsOnlyWhereTheModelsAre
- Verify: test TestWorkerWrapper_AMacWithModelsOffersAPrivateVM
- Implementation: internal/fleet/types.go
- Implementation: internal/install/worker.go
- Test-source: internal/fleet/privatemodels_test.go
- Test-source: internal/install/workerwrapper_models_test.go

#### Scenario: One Mac of three has the model folder

- **WHEN** fleet.yaml gains a private pool and only one worker has a model in the folder
- **THEN** the private VM is made on that Mac, beside its macOS and Linux VMs, and on no other

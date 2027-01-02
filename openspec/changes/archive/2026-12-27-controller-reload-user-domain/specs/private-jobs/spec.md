## MODIFIED Requirements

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

## MODIFIED Requirements

### Requirement: F7 A private pool shares only its models, read-only

A pool's privateModels SHALL be accepted only on a network: offline macOS pool, with plain model
names and a server path inside the share, and its VMs SHALL share exactly /Users/Shared/grove-models,
read-only, so no home directory or other host file reaches a private job's guest. The Orchard controller unit
grove renders SHALL turn on host folder sharing when fleet.yaml has such a pool.

- Formal: none (a fixed host path and validation, checked by the fleet and serve tests)
- Verify: test TestSpecValidate_PrivateModels
- Verify: test TestPlan_PrivateModelsShareIsReadOnlyAndFixed
- Verify: test TestPoolConfigs_PrivateModels
- Verify: test TestControlPlanePlan_ControllerPlistHostDirsForPrivateModels
- Implementation: internal/fleet/types.go
- Implementation: internal/fleet/load.go
- Implementation: internal/fleet/reconcile.go
- Implementation: internal/install/orchardunit.go
- Test-source: internal/fleet/privatemodels_test.go
- Test-source: internal/install/orchardunit_test.go

#### Scenario: privateModels on a shared pool

- **WHEN** fleet.yaml gives a shared or isolated pool privateModels
- **THEN** fleet.yaml does not load

#### Scenario: A private pool is the only pool that shares a folder

- **WHEN** fleet.yaml has a private pool and no hostXcode pool
- **THEN** the controller unit carries --insecure-allow-host-dirs

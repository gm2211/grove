## ADDED Requirements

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

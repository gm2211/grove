# Stop waiting for a moment without jobs before reloading the Orchard controller

## Why

`grove serve` looks again every minute while a job keeps it from reloading a drifted controller, but
on a fleet that always has a job that wait never ends, and a new private pool never gets the folder
rule its VMs need.

## What Changes

- After half an hour with a job at every look, grove reloads the controller while shared-pool jobs
  run. They run through Nomad and don't notice; only scheduling pauses, for seconds.
- A pending or running job of an isolated pool (sealed or private), which reaches its VM through
  Orchard, or of a pool this process doesn't know, still blocks the reload. So does an open join
  request. A reload stays at most once a day, with the same rollback.

## Impact

- `internal/cli/serve_controller_heal.go`, `internal/cli/serve.go`; requirement F7 in `private-jobs`.

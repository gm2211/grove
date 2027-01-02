# The image allow list is read for each job

## Why

Grove read a pool's `environments.allow` only when `grove serve` started. On 2027-01-01 an image
allowed at 16:10 UTC was still refused two hours later, because the restart waited for running jobs,
and its checks went to Macs instead.

## What Changes

- Submit and placement read the list from fleet.yaml for each job. While the file does not load, the
  last list that did stays in force.
- An image taken off the list is refused from the next job on.

## Impact

- Affected specs: dispatch (S11)
- Affected code: internal/dispatch/service.go, internal/dispatch/placement.go, internal/cli/serve.go

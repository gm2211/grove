# VMs still booting after an update are no failure

## Why

On 2027-01-01 the rollout of 0.1.140 and of 0.1.141 each stopped at the MacBook Pro with "runs no job since it
updated". The test job ran while that Mac's VMs were being rebuilt by the update, and was tried again only ten
minutes later. Nothing was wrong with either version.

## What Changes

- For 20 minutes after a worker reports a new version, a test that found its VMs not up yet leaves the worker
  "being checked" and is repeated every 2 minutes.
- A VM that takes the test job and doesn't run it still stops the rollout at once. The 30-minute limits for
  a problem and for going back a version still count from the first failure.

## Impact

- Affected specs: fleet (F1)
- Affected code: internal/nomadprobe/watch.go

# Look again soon when the Orchard controller can't be reloaded yet

## Why

`grove serve` looked at the controller 5 minutes after it started and then every 30 minutes, and
reloaded it only when no job was running at that moment. With short builds arriving every minute or
two, a new private pool could wait hours for the folder rule its VMs need.

## What Changes

- A look that finds a job running is repeated a minute later. Every other look stays 30 minutes
  apart, and a reload still happens only while no job is pending or running, at most once a day.

## Impact

- `internal/cli/serve_controller_heal.go`; requirement F7 in `private-jobs`.

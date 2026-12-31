# A waiting job doesn't rewrite the job history

## Why

jobs.json is written whole on every change. While a Mac is overloaded, each reconcile of a queued job
moves its `pendingSince` and often its reason, which names the Mac's load, so each one was a change. On
2026-12-31, with a few queued jobs followed, `grove serve` wrote 22 MB about every second and used 85%
of a core on the very Mac that was overloaded.

## What Changes

- Why and since when a queued job waits is written with the next other change, or every 30 seconds. Every
  other change is still written at once, and a write that failed is tried again on the next put.
- A crash can lose up to 30 seconds of how long a job was held, which only starts its pending timeout
  that much earlier.

## Impact

- `internal/dispatch/store.go`; requirement H1 in `dispatch`.

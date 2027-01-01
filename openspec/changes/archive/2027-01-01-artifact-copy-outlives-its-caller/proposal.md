# A finished job's files are copied whoever is asking

## Why

Job 0b9841b9d086fd09 succeeded, and its build was lost: the copy of `./artifacts` ran on the request
that first saw the job ended, and that client hung up ("context canceled"). The copy is made once.

## What Changes

- The copy and the listing after it no longer end with the request that started them. The copy's own
  two-minute limit stays.

## Impact

- Affected specs: artifacts (A2)
- Affected code: internal/dispatch/service.go

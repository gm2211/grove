# A job whose work was lost says so, and its log can be read in pieces

## Why

On 2026-12-31 four of Argos's agent jobs on one Mac's VM ended as a success with an empty artifacts list.
The VM's disk had grown by 72 GB. Over Nomad's disk limit, Nomad deletes a job the moment it ends, so the
work was gone before grove copied it, and grove took the missing directory for a job that left nothing and
logged nothing. Argos then kept every agent off grove for a day.

The same jobs' logs, read in pieces by `offset`, repeated stderr up to seven times and missed the end of
stdout, because the two streams are merged in a different order on every request.

## What Changes

- A missing `./artifacts` is checked against the job's own directory. When that is gone too, the job says
  so in `artifactsError` and grove logs it. Any other failure is tried three times, then reported the same way.
- Each NDJSON log line carries `streamOffset`, and `sinceStdout` and `sinceStderr` resume each stream.

## Impact

- `internal/dispatch/shared_artifacts.go`, `internal/server/handlers_jobs.go`; requirements A2 and A3 in `artifacts`.

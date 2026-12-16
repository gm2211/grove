# Grove verification

Run `spec/check.sh` at the repository root to refresh Go evidence and run the gate.
See [setup, checks and assumptions](../spec/README.md#running-it) and
[OpenSpec requirements](../openspec/specs). Use `./formal/specify guide` for CLI help.

When upgrading, review `upgrade --dry-run` with the new release, update the version and
archive digest in the CI workflow, and run `./formal/specify doctor`.

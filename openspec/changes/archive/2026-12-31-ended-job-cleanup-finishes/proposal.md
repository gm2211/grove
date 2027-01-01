# An ended macOS job's files are always deleted

## Why

A macOS job's cleanup dropped the job's record, then deleted its files as the job user. A job starting
in the same VM at that moment saw no other job and killed every process of that user, the deletion
included. On 2026-12-31 a test job left 239 MB behind, 29 of the 36 top-level items of its checkout.

## What Changes

- The record stays, for 15 minutes at most, until the deletion is done. The leftovers of an idle VM are
  still killed before the deletion, and again after it.

## Impact

- `nomad/jobs/{build,agent,shell}.nomad.hcl`; requirement I10 in `install`.

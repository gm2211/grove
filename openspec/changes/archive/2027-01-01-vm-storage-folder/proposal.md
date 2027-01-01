# A Mac can keep its VMs on another drive

## Why

A worker's VMs and images always sat in `~/.tart`, on the Mac's own disk. The Studio was down to 51 GiB
free, and its owner wants to give grove an external drive (asked for on 2027-01-01).

## What Changes

- `grove worker storage <folder>` moves this Mac's VMs to a folder, `default` moves them back, and no
  argument shows where they are. It is recorded as `worker.vmStorage`.
- A missing drive stops the worker instead of filling the Mac's own disk.
- `grove doctor` gets a `vm-storage` row, and its free-space row looks at the chosen folder.

## Impact

- Affected specs: install (I12 added)
- Affected code: internal/install/vmstorage.go, the Tart shim and worker wrapper, internal/cli/worker_storage.go

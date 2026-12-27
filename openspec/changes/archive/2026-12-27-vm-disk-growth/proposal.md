# Rebuild a VM for its disk growth, never its size

## Why

grove 0.1.128 rebuilt an idle macOS VM once its worker reported 60 GB for it. Tart reports a clone's
allocated size, which counts the blocks it shares with its image, so a fresh VM of a large image
already holds more than that; and a rebuilt VM keeps its name, so the worker's report, up to five
minutes old, was its predecessor's. The Studio and servers-MacBook-Pro rebuilt their macOS VM about
every 35 seconds.

## What Changes

- `recycleDiskGiB` is growth since the VM's first reading taken 15 minutes or more after it started
  (40 GB for macOS by default). A VM is never rebuilt for its size alone.
- `grove serve` keeps the first readings across ticks (`fleet.VMDiskGrowth`).

## Impact

- `internal/fleet/vmdisk.go`, `internal/fleet/reconcile.go`, `internal/cli/serve.go`; requirement F8
  in `fleet`.

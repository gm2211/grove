## MODIFIED Requirements

### Requirement: F8 A VM that outgrew its disk is rebuilt when idle

A shared VM whose worker's broker reports that it has grown on the worker Mac's disk by at least its
pool's `recycleDiskGiB` GB since its first reading taken 15 minutes or more after it started (40 GB
for a macOS pool by default, off for Linux unless set) SHALL be rebuilt by Plan, only while idle and
never while the tick can't tell; a VM SHALL never be rebuilt for its size alone; the report SHALL
carry VM names and whole GB only, read strictly.

- Formal: none (one threshold per VM per tick over what the worker reported, with the same idle rule as L10; pinned by the tests)
- Verify: test TestPlan_RebuildsAnIdleVMThatOutgrewItsDisk
- Verify: test TestRecycleDiskGiB_DefaultsToMacOSOnly
- Verify: test TestTartSourcesDiskGB
- Verify: test TestGroveReportCarriesVMDisks
- Implementation: internal/fleet/vmdisk.go
- Implementation: internal/fleet/types.go
- Implementation: internal/fleet/reconcile.go
- Implementation: internal/broker/source.go
- Implementation: internal/server/handlers_update.go
- Implementation: internal/cli/broker.go
- Implementation: internal/cli/serve.go
- Test-source: internal/fleet/vmdisk_test.go
- Test-source: internal/broker/source_test.go
- Test-source: internal/server/vm_disks_report_test.go

#### Scenario: A macOS VM grows through a day of jobs

- **WHEN** the Studio's macOS VM has grown from 30 GB to 85 GB and its job ends
- **THEN** the next Plan deletes and recreates it, and a fresh VM gives the disk back

#### Scenario: A fresh VM of a large image

- **WHEN** a rebuilt VM keeps its name, its worker still reports its predecessor's size, and the fresh
  VM itself starts at 75 GB because Tart counts the blocks it shares with its image
- **THEN** Plan leaves it alone until it has grown by the pool's limit

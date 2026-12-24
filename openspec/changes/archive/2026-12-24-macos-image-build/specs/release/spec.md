## ADDED Requirements

### Requirement: R6 A macOS image is built with its pinned Go and scanned whole

The macOS worker image's Nomad SHALL be built with exactly the Go toolchain its build script pins,
whatever Go the build Mac has, and that toolchain SHALL be checked against Go's public checksum
database whatever the Mac's own Go settings say. The scan of the stopped image SHALL read the guest's files without
regard to which guest user owns them.

- Formal: none (host scripts around go and hdiutil; the tests run the first and read the mount options of the others)
- Verify: test TestBuildWorkerNomad_UsesItsPinnedGo
- Verify: test TestTartVMScan_ReadsRootOnlyFiles
- Implementation: scripts/build-worker-nomad.sh
- Implementation: images/scan/scan-tart-vm.sh
- Implementation: images/scan/scrub-tart-vm.sh
- Test-source: scripts/worker_image_build_test.go

#### Scenario: The build Mac has a newer Go

- **WHEN** `make images-macos` runs on a Mac whose Go is newer than the pinned one
- **THEN** that Go fetches the pinned toolchain and Nomad is built with it

#### Scenario: A file only the guest's root may read holds a tailnet name

- **WHEN** the stopped image is scanned from the build Mac
- **THEN** the scan reads that file and fails

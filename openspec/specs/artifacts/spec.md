# artifacts Specification

## Purpose

A job's artifacts live under its own directory, and a request names a file only inside it.

## Requirements

### Requirement: S9 An artifact path stays inside

An artifact path SHALL NOT leave the job's artifact directory.

- Formal: lean spec/lean/Grove/ArtifactPath.lean Grove.ArtifactPath.S9_contained
- Verify: test TestSpec_SafeArtifactPathMatchesLean
- Implementation: internal/artifacts/artifacts.go
- Implementation: internal/artifacts/fs.go
- Test-source: internal/server/spec_conformance_test.go

#### Scenario: A path with dot segments

- **WHEN** an artifact request names ../ outside the job's directory
- **THEN** the path is refused

### Requirement: A1 The artifact store keeps free space

The artifact store SHALL refuse an upload, and stop one of unknown size part way, that would leave
less than 5 GiB free on its volume, and SHALL leave nothing of it behind.

- Formal: none (one free-space comparison before and during a copy; the tests drive Put with a faked volume)
- Verify: test TestPutRefusesWhatWouldTakeTheVolumeBelowMinFree
- Verify: test TestPutStopsAnUploadOfUnknownSizeWhenTheDiskFillsUp
- Implementation: internal/artifacts/fs.go
- Test-source: internal/artifacts/lowdisk_test.go

#### Scenario: Many jobs upload inside one retention window

- **WHEN** an upload would take the control plane's volume below 5 GiB free
- **THEN** Put fails with ErrLowDisk and no file or staged copy stays

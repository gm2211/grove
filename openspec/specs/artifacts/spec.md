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

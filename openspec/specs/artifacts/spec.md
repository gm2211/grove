# Job artifacts

## Purpose

Keep each job’s artifacts inside its own directory.

## Requirements

### Requirement: S9 artifact-path-stays-inside

Grove SHALL ensure that an artifact path can't leave the job's artifact directory.

#### Scenario: Parent traversal

- **WHEN** an artifact path contains a parent traversal outside the job directory
- **THEN** Grove rejects it

S9. Attackers C and J. Proved, and the Go check agrees with the Lean one.

- Formal: lean spec/lean/Grove/ArtifactPath.lean Grove.ArtifactPath.S9_contained
- Implementation: internal/server/handlers_jobs.go
- Test-source: internal/server/spec_conformance_test.go
- Verify: test TestSpec_SafeArtifactPathMatchesLean

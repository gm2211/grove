# release Specification

## Purpose

grove is its own Homebrew tap: GoReleaser rewrites Formula/grove.rb on main at every release.

## Requirements

### Requirement: R1 The Homebrew formula installs only this repository's releases

Every download the Homebrew formula names SHALL be a release archive of gm2211/grove for the
formula's own version, with its SHA-256 beside it.

- Formal: none (the formula is generated text with no state to model; the test reads the committed file)
- Verify: test TestFormula_EveryDownloadIsAPinnedReleaseOfItsVersion
- Implementation: Formula/grove.rb
- Test-source: internal/conformance/formula_test.go

#### Scenario: A release rewrites the formula

- **WHEN** GoReleaser commits a new Formula/grove.rb
- **THEN** each url is a gm2211/grove release archive of that version and is followed by its SHA-256

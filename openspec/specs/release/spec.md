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

### Requirement: R2 A release from one Mac pushes only a tag

scripts/release.sh SHALL push nothing but the next release tag at main's tip, and only after
scripts/check.sh passed on that commit. A dry run and a failed check SHALL push nothing.

- Formal: none (a shell script over git and two other scripts, with no state to model; the tests run it against a throwaway origin)
- Verify: test TestRelease_PushesOnlyTheTagAndOnlyAfterTheChecksPass
- Verify: test TestRelease_FailedChecksPushNothing
- Verify: test TestRelease_DryRunPushesNothing
- Implementation: scripts/release.sh
- Test-source: scripts/release_test.go

#### Scenario: The checks fail

- **WHEN** scripts/check.sh exits non-zero on main's tip
- **THEN** no ref on origin changes

### Requirement: R3 The previous release reads what this one saves

Every check (`scripts/check.sh`) SHALL save each of the control plane's state files with this tree's
code, every field set, and load them with the previous release's code, failing when that release
can't read a file or loses a field it knows, since a failed update goes back to that release.

- Formal: none (a round trip of each file between two source trees; the TestStateCompat tests run it and the script runs them across releases)
- Verify: test TestStateCompat
- Implementation: internal/statecompat/statecompat.go
- Implementation: scripts/check-old-reads-new.sh
- Implementation: scripts/check.sh
- Test-source: internal/dispatch/state_compat_test.go
- Test-source: internal/fleet/state_compat_test.go
- Test-source: internal/server/state_compat_test.go

#### Scenario: A renamed field

- **WHEN** this tree renames a field of a saved file that the previous release reads
- **THEN** the previous release's TestStateCompat fails and the check fails

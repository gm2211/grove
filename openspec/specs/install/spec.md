# install Specification

## Purpose

What the role installer downloads onto a machine.

## Requirements

### Requirement: I1 Downloads are pinned and verified

Every binary the installer downloads from outside grove's own releases SHALL be a named version with
a SHA-256 pinned in code for the platform, and a download whose checksum differs SHALL be deleted
and nothing installed from it. A platform with no pin SHALL be refused.

- Formal: none (a table of pins and one compare, with no state to model; the tests drive the planner through the fake runner)
- Verify: test TestPinnedChecksumsCoverEverySupportedPlatform
- Verify: test TestPinnedTartDownloadIsVersionedNotLatest
- Verify: test TestPinnedNomadDownloadIsVersionedNotLatest
- Verify: test TestFetchVerifiedFailsClosedOnMismatch
- Verify: test TestControlPlanePlan_LinuxNomadMismatchFailsStep
- Implementation: internal/install/download.go
- Test-source: internal/install/download_test.go

#### Scenario: A checksum mismatch

- **WHEN** the downloaded Nomad archive's SHA-256 differs from the pin
- **THEN** the file is deleted and no install, chmod or unzip runs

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

### Requirement: I4 grove's own Tart keeps up with the pinned release

When the Tart in effect on a worker is the copy grove installed from the release tarball and it is
older than the pinned release, or its version cannot be read, the worker install SHALL reinstall it
from that release, re-make the background-only copy and restart the worker. grove SHALL NOT downgrade
a newer one, and SHALL NOT upgrade a Tart that Homebrew or anyone else installed. The doctor SHALL
fail for a Tart older than the pinned release, whatever installed it.

- Formal: none (one version compare deciding one install step, with no state to model; the tests drive the step, the plan and the doctor through the fake runner)
- Verify: test TestTartStep_UpgradesOnlyAnOlderManagedTart
- Verify: test TestTartStep_LeavesAnOldHomebrewTartAlone
- Verify: test TestTartUpgrade_RemakesTheCopyAndRestartsTheWorker
- Verify: test TestDoctorTartVersion
- Implementation: internal/install/tartinstall.go
- Implementation: internal/install/doctor.go
- Implementation: internal/install/tartheadless.go
- Test-source: internal/install/tartinstall_test.go

#### Scenario: The pinned release moves

- **WHEN** grove's own Tart is 2.37.0, the pin is newer and the worker install runs again
- **THEN** the pinned release replaces it, the copy is re-made from it and the worker restarts

#### Scenario: Homebrew's Tart is old

- **WHEN** the Tart in effect is Homebrew's and older than the pin
- **THEN** the install leaves it, and the doctor fails with `brew upgrade tart` as the remedy

### Requirement: I2 A worker's login keychain is reported and unlocked, never stored

A worker Mac's wrapper SHALL say whether the worker user's login keychain is unlocked in the worker
daemon's session (unlocked, locked, or unlock-failed after a wrong password) in a file holding only
that word, the broker SHALL report only those words, and the control plane SHALL list a locked one as
a needs-unlock problem of that worker so the Map offers Unlock keychain before a VM fails on it. The
password typed in SHALL reach the keychain only through memory, the broker's poll and the FIFO, never
a file, argv or log.

- Formal: none (a status word relayed through a file and a header, with no state machine to model; the tests drive the wrapper text, the reader and the control plane end to end)
- Verify: test TestReadKeychainState
- Verify: test TestWorkerWrapperWritesTheKeychainState
- Verify: test TestBrokerSyncReportsTheKeychain
- Implementation: internal/install/loginkeychain.go
- Implementation: internal/server/handlers_keychain.go
- Test-source: internal/install/keychainstate_test.go
- Test-source: internal/server/broker_keychain_state_test.go

#### Scenario: A worker's keychain is locked after a reboot

- **WHEN** a worker's broker reports its login keychain locked
- **THEN** /fleet lists a needs-unlock problem for that worker with no VM, and it goes once the broker reports it unlocked

### Requirement: I3 grove's own files never fill a host's disk

`grove serve` and every worker's broker SHALL keep what grove leaves on a host bounded: each `*.log`
in grove's log directories past 64 MiB SHALL be cut back in place to its last 8 MiB (launchd never
rotates them), only the newest two `grove.<version>.bak` binaries a self-update kept SHALL stay, and
on a worker Mac Tart's cached images and IPSWs that no clone opened in 7 days SHALL be pruned
through the Grove Tart shim, never a VM. Only regular files this user owns SHALL be touched, never
through a symlink.

- Formal: none (periodic housekeeping over files with no shared state to model; the tests drive each rule on real files and the fake runner)
- Verify: test TestCapLogsTrimsOnlyBigOwnedLogsToTheirTail
- Verify: test TestCapLogsAppendingWriterAcrossATrim
- Verify: test TestCapLogMarkerNamesWhatWasKept
- Verify: test TestPruneUpdateBackupsKeepsTheNewestByVersion
- Verify: test TestDiskGuardPrunesTartCachesOnlyThroughTheShim
- Implementation: internal/install/diskguard.go
- Test-source: internal/install/diskguard_test.go

#### Scenario: A daemon's log passes 64 MiB

- **WHEN** a worker's broker.err.log, held open by launchd in append mode, grows past 64 MiB
- **THEN** it is cut to its last 8 MiB from a line boundary behind a marker line, and the daemon's next line lands at the new end

#### Scenario: Many self-updates

- **WHEN** grove.0.1.9.bak, grove.0.1.10.bak, grove.0.1.99.bak and grove.0.1.100.bak sit beside grove
- **THEN** only grove.0.1.100.bak and grove.0.1.99.bak stay

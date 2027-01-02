# signer Specification

## Purpose

One process holds the App Store Connect key and uploads apps with it. Jobs, agents and the control plane
can ask for an upload and never see the key. Design: docs/SIGNER.md.

## Requirements

### Requirement: G1 Only a listed app's own build of a merged commit is uploaded

The signer SHALL upload an app only when the app is on the list root installed and grove's own record
says that a build job ended in success after running exactly that app's build script, with no
environment variable, secret, credential or toolchain of its own, on a full commit of that app's
repository that GitHub says is on the app's branch, and only when the archive grove holds for that
job is that app, with that build number, and holds nothing with an app id outside it. It SHALL write
nothing outside its own folder while it unpacks an archive.

- Verify: test TestShip_Refuses
- Verify: test TestUnpack_RefusesWhatLeavesTheFolder
- Verify: test TestParseApps_IsStrict
- Verify: test TestScript_RoundTrips
- Verify: test TestWeb_AsksGroveAndGitHub
- Implementation: internal/signer/policy.go
- Implementation: internal/signer/archive.go
- Implementation: internal/signer/grove.go
- Implementation: internal/signer/signer.go
- Test-source: internal/signer/signer_test.go

#### Scenario: A job built code that was never merged

- **WHEN** an agent asks the signer to upload a build of a commit that is only on a pull request
- **THEN** the signer refuses before it opens its key, and nothing is sent to Apple

#### Scenario: A job ran another script

- **WHEN** a job's script is the app's build script with one more command in front of it
- **THEN** the signer refuses

### Requirement: G2 The signing key never leaves the signer

The App Store Connect key SHALL be kept only encrypted to this Mac's Secure Enclave, in a file of the
signer's own user. It SHALL be a plain file only while Apple's tool runs, mode 0600, in a folder
deleted when the run ends, and SHALL NOT appear in an argument, an environment variable, a log, an
error or any answer. Nothing a run leaves in the signer's temporary folders SHALL outlive the run, and
a key Apple does not accept for every listed app SHALL NOT replace the one in use.

- Verify: test TestShip_UploadsOnceAndLeavesNothingBehind
- Verify: test TestHandler_NeverGivesTheKeyBack
- Verify: test TestSetKey_KeepsTheOldKeyWhenAppleRefusesTheNewOne
- Verify: test TestRedact
- Implementation: internal/signer/key.go
- Implementation: internal/signer/seal.swift
- Implementation: internal/signer/exec.go
- Implementation: internal/signer/api.go
- Implementation: internal/signer/signer.go
- Test-source: internal/signer/signer_test.go

#### Scenario: Somebody asks the signer what it holds

- **WHEN** an allowed user reads the signer's status
- **THEN** it says whether there is a key, and shows neither the key nor its id

### Requirement: G3 A commit is uploaded once

The signer SHALL answer a request for a commit it has already uploaded with that upload, without
uploading again, SHALL refuse a build number App Store Connect already has from anything else, and
SHALL settle an upload that was cut short by asking App Store Connect whether the build arrived.

- Verify: test TestShip_UploadsOnceAndLeavesNothingBehind
- Verify: test TestShip_AfterAnInterruptedUpload
- Verify: test TestAppStoreConnect_HasBuild
- Implementation: internal/signer/ledger.go
- Implementation: internal/signer/apple.go
- Implementation: internal/signer/signer.go
- Test-source: internal/signer/signer_test.go

#### Scenario: The connection drops at the end of an upload

- **WHEN** the same build is asked for again after Apple received it but the signer saw an error
- **THEN** the signer records it as uploaded and sends nothing

### Requirement: G4 Only an admin decides what the signer may upload

The signer SHALL run as a macOS user of its own that nobody can log in as, never root and never a user
who may connect to it. Its program, its sealing tool and its list of apps SHALL be files only root can
change, installed by `grove doctor --fix` from a grove the worker user cannot change. A list that
differs from the installed one SHALL be installed only after an admin saw it and agreed, and the
signer SHALL NOT update itself.

- Verify: test TestFixSigner_SetsItUpOnAnAdminsYes
- Verify: test TestFixSigner_ChangesNothingWithoutAYes
- Verify: test TestFixSigner_Refuses
- Verify: test TestLookupSignerUser
- Verify: test TestCheckSigner
- Implementation: internal/install/signer.go
- Implementation: internal/install/roothelper.go
- Implementation: internal/install/doctor.go
- Implementation: internal/cli/doctor.go
- Test-source: internal/install/signer_test.go

#### Scenario: An agent adds an app to the list

- **WHEN** the worker user writes a list with one more app
- **THEN** the signer keeps its old list until an admin runs `grove doctor --fix` and says yes to the new one

### Requirement: G5 Shipping builds first and asks once

`grove signer ship` SHALL build the app's commit in grove and then ask the signer for it, and SHALL
stop before the build when the signer does not know the app, has no key or already uploaded that
commit. `grove signer apps` SHALL only ask for a list, never install one.

- Verify: test TestSignerShip_SaysNoBeforeBuilding
- Verify: test TestWaitForBuild
- Verify: test TestSignerApps_OnlyAsks
- Implementation: internal/cli/signer.go
- Test-source: internal/cli/signer_test.go

#### Scenario: The commit is already on TestFlight

- **WHEN** a deploy runs `grove signer ship` for a commit that was uploaded before
- **THEN** it says so and ends well, and no build runs

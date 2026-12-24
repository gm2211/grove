## ADDED Requirements

### Requirement: R4 The images' formal tools are pinned, proven and replaced whole

The Linux runner image and the macOS worker image SHALL install Specify and every tool its gate runs
from versions and SHA-256 hashes committed in images/formal-tools, and SHALL run each one before the
image is finished. A download that does not match its pin SHALL install nothing and leave the
version that was there.

- Formal: none (a shell installer over downloads, with no state to model; the tests run it against a fake download)
- Verify: test TestFormalTools_EveryDownloadIsPinned
- Verify: test TestFormalTools_ImagesInstallAndVerifyEveryTool
- Verify: test TestInstall_OnlyPinnedBytesReplaceATool
- Implementation: images/formal-tools/install.sh
- Implementation: images/formal-tools/verify.sh
- Implementation: images/formal-tools/npm/package.json
- Implementation: images/formal-tools/pins/ael.env
- Implementation: images/formal-tools/pins/apalache.env
- Implementation: images/formal-tools/pins/dafny.env
- Implementation: images/formal-tools/pins/lean.env
- Implementation: images/formal-tools/pins/quint-evaluator.env
- Implementation: images/formal-tools/pins/specify.env
- Implementation: images/formal-tools/pins/tla.env
- Implementation: images/formal-tools/pins/verus.env
- Implementation: images/macos-worker/macos-worker.pkr.hcl
- Test-source: images/formal-tools/formaltools_test.go

#### Scenario: An archive changes at its source

- **WHEN** a tool's download has another SHA-256 than its pin
- **THEN** the install fails and the tool's current version is the one from before

### Requirement: R5 New formal tools reach the fleet only through a commit

A newer Specify SHALL reach the images only as committed pins, taken from Specify's own release with
the hashes it names, and the runner image built from them SHALL become grove's default only as a
committed digest of an image the registry has. A shared macOS VM SHALL bring its image's tools up to
the running grove's pins before its Nomad client takes a job, and SHALL still take jobs when that
fails.

- Formal: none (scripts that rewrite a pin, and a rendered startup script; the tests run them)
- Verify: test TestUpdate_RefusesAnArchiveSpecifyDoesNotName
- Verify: test TestPinRunnerImage_WritesOnlyAPushedDigest
- Verify: test TestDefaultRunnerImageIsPinnedByDigest
- Verify: test TestFormalTools_UpdatedBeforeNomadRestarts
- Verify: test TestFormalTools_ScriptRunsTheEmbeddedInstaller
- Implementation: images/formal-tools/update.py
- Implementation: images/formal-tools/embed.go
- Implementation: internal/fleet/formaltools.go
- Implementation: internal/fleet/scripts.go
- Implementation: internal/dispatch/nomadjobs.go
- Implementation: scripts/pin-runner-image.sh
- Test-source: images/formal-tools/formaltools_test.go
- Test-source: internal/fleet/formaltools_test.go
- Test-source: internal/dispatch/runnerimage_test.go
- Test-source: scripts/pin_runner_image_test.go

#### Scenario: Specify releases a new version

- **WHEN** update.py runs after a Specify release
- **THEN** the pins name that release and the tool versions it was checked with, and nothing else changes until they are committed

#### Scenario: The broker can't reach GitHub at a VM's boot

- **WHEN** the update of a macOS VM's tools fails
- **THEN** the VM keeps its image's tools and its Nomad client starts

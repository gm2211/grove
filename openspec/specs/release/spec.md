# release Specification

## Purpose

grove is its own Homebrew tap: GoReleaser rewrites Formula/grove.rb on main at every release. Its
images carry Specify and the tools Specify's gate runs, pinned in images/formal-tools.

## Requirements

### Requirement: R1 The Homebrew formula installs only this repository's releases

Every download the Homebrew formula names SHALL be a release archive of gm2211/grove for the
formula's own version, with its SHA-256 beside it.

- Verify: test TestFormula_EveryDownloadIsAPinnedReleaseOfItsVersion
- Implementation: Formula/grove.rb
- Test-source: internal/conformance/formula_test.go

#### Scenario: A release rewrites the formula

- **WHEN** GoReleaser commits a new Formula/grove.rb
- **THEN** each url is a gm2211/grove release archive of that version and is followed by its SHA-256

### Requirement: R2 A release from one Mac pushes only a tag

scripts/release.sh SHALL push nothing but the next release tag at main's tip, and only after
scripts/check.sh passed on that commit. A dry run and a failed check SHALL push nothing.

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

### Requirement: R4 The images' formal tools are pinned, proven and replaced whole

The Linux runner image and the macOS worker image SHALL install Specify and every tool its gate runs
from versions and SHA-256 hashes committed in images/formal-tools, and SHALL run each one before the
image is finished. A download that does not match its pin SHALL install nothing and leave the
version that was there.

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

### Requirement: R6 A macOS image is built with its pinned Go and scanned whole

The macOS worker image's Nomad SHALL be built with exactly the Go toolchain its build script pins,
whatever Go the build Mac has, and that toolchain SHALL be checked against Go's public checksum
database whatever the Mac's own Go settings say. The scan of the stopped image SHALL read the guest's files without
regard to which guest user owns them.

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

### Requirement: R7 Autorelease cuts a release only for shipped changes at main's tip

.github/scripts/next-release-tag.sh SHALL name the next patch tag only for the commit that is
origin/main's tip, and only when a path a release is built from changed since the latest vX.Y.Z tag
(or that tag's release lacks build provenance). A commit behind main's tip and a change to docs and
other unshipped paths alone SHALL name no tag.

- Verify: test TestAutorelease_ShippedChangeAtMainsTipRaisesThePatch
- Verify: test TestAutorelease_DocsOnlyChangeCutsNoRelease
- Verify: test TestAutorelease_CommitBehindMainsTipCutsNoRelease
- Implementation: .github/scripts/next-release-tag.sh
- Test-source: scripts/autorelease_test.go

#### Scenario: Only docs changed since the latest tag

- **WHEN** main's tip differs from the latest vX.Y.Z tag only under docs/
- **THEN** next-release-tag.sh prints `tag=` and no release is cut

#### Scenario: Two pushes land before the first run starts

- **WHEN** autorelease runs for a commit that is no longer main's tip
- **THEN** it prints `tag=` and leaves the release to the newer commit's run

### Requirement: R8 The docs show only images that exist and screenshots of the mock UI

Every image README.md and docs/*.md show by a relative link SHALL be a file in the repository,
docs/screenshots SHALL hold exactly the files ui/scripts/screenshots.mjs captures from the mock UI,
and every diagram under docs/diagrams SHALL be an editable Excalidraw scene with its PNG and SVG
renders beside it.

- Verify: test TestDocs_EveryLinkedImageExists
- Verify: test TestDocs_ScreenshotsAreOnlyWhatTheCaptureScriptWrites
- Verify: test TestDocs_EveryDiagramHasItsSceneAndRenders
- Implementation: docs/screenshots/walkthrough.gif
- Implementation: docs/diagrams/architecture.excalidraw
- Implementation: docs/diagrams/credential-broker.excalidraw
- Implementation: ui/scripts/screenshots.mjs
- Test-source: internal/conformance/docs_test.go

#### Scenario: A screenshot is added by hand

- **WHEN** a file the capture script does not write is added to docs/screenshots
- **THEN** TestDocs_ScreenshotsAreOnlyWhatTheCaptureScriptWrites fails

### Requirement: R9 A Linux worker runs x86_64 binaries through Rosetta when the VM has it

The Linux worker's boot unit SHALL register the host's Rosetta translator with binfmt_misc using the
registration string Apple documents for x86_64 ELF, and a VM started without the Rosetta share SHALL
boot without registering anything.

- Verify: test TestRosettaBinfmt_RegistersTheDocumentedMagicOnlyWithTheShare
- Implementation: images/linux-worker/files/rosetta-binfmt.sh
- Test-source: scripts/worker_image_scripts_test.go

#### Scenario: No Rosetta share

- **WHEN** the VM was started without `--rosetta rosetta`
- **THEN** the script exits 0 and registers nothing

### Requirement: R10 A macOS image is accepted only after its Nomad ran a job

The macOS image build SHALL accept the image's Nomad only when a raw_exec batch job completed on it
with exit code 0 and printed its marker, not because an agent process started.

- Verify: test TestVerifyNomad_AcceptsOnlyAJobThatRanAndPrintedTheMarker
- Implementation: images/macos-worker/scripts/verify-nomad.sh
- Test-source: scripts/worker_image_scripts_test.go

#### Scenario: The job ran but printed something else

- **WHEN** the acceptance job completes without printing GROVE_IMAGE_NOMAD_OK
- **THEN** the build fails

### Requirement: R11 One script lints every language the repository has

scripts/lint-all.sh SHALL run a marker-fenced section for each of Go, TypeScript, JavaScript and Python
(golangci-lint, eslint with eslint.config.mjs, ruff) and exit non-zero when any linter reports a problem.

- Verify: test TestLintAllMarkersAndFailureExit
- Implementation: scripts/lint-all.sh
- Implementation: eslint.config.mjs
- Test-source: scripts/lint_all_test.go

#### Scenario: A linter finds a problem

- **WHEN** one linter exits non-zero
- **THEN** scripts/lint-all.sh exits non-zero

### Requirement: R12 One script runs every formal check

`scripts/check.sh` SHALL install its pinned tools and run every test, model, proof and query of
`spec/check.sh`, the UI tests and Specify's gate. A tool or check that can't run SHALL fail it.

- Verify: test TestCheck_RunsEveryFormalCheckAndSkipsNone
- Implementation: scripts/check.sh
- Implementation: spec/check.sh
- Test-source: scripts/merge_hook_test.go

#### Scenario: The model checker is missing

- **WHEN** a Mac without Quint, Lean or CodeQL runs scripts/check.sh and a download fails
- **THEN** the check fails and the pull request does not merge

### Requirement: R13 Agents leave merging to Argos

The repository's Claude Code hook SHALL refuse a command that merges a pull request or pushes to
`main`, and SHALL let every other command through. Argos merges once its checks pass.

- Verify: test TestMergeHook_RefusesOnlyDirectMerges
- Implementation: .claude/hooks/merge-through-argos.sh
- Test-source: scripts/merge_hook_test.go

#### Scenario: An agent tries to merge

- **WHEN** an agent runs `gh pr merge` in this repository
- **THEN** the hook blocks the command and says how to ask Argos for the merge

# artifacts Specification

## Purpose

A job's artifacts live under its own directory, and a request names a file only inside it.

## Requirements

### Requirement: S9 An artifact path stays inside

An artifact path SHALL NOT leave the job's artifact directory.

- Invariant: yes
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

- Verify: test TestPutRefusesWhatWouldTakeTheVolumeBelowMinFree
- Verify: test TestPutStopsAnUploadOfUnknownSizeWhenTheDiskFillsUp
- Implementation: internal/artifacts/fs.go
- Test-source: internal/artifacts/lowdisk_test.go

#### Scenario: Many jobs upload inside one retention window

- **WHEN** an upload would take the control plane's volume below 5 GiB free
- **THEN** Put fails with ErrLowDisk and no file or staged copy stays

### Requirement: A2 A job whose artifacts are lost says so

When a shared-pool build or agent job ends and grove cannot copy its `./artifacts`, the job SHALL say
why in `artifactsError`, and SHALL NOT read like a job that left nothing. A copy that failed for any
other reason than deleted files SHALL be tried three times. The copy SHALL NOT end because whoever
asked about the job stopped waiting.

- Formal: quint spec/quint/lostwork.qnt honest main=lostworkFixed
- Formal: quint spec/quint/lostwork.qnt honest main=lostworkBefore expect=fails
- Formal: quint spec/quint/lostwork.qnt lostIsSaid main=lostworkBefore expect=fails
- Formal: quint spec/quint/lostwork.qnt lostIsSaid main=lostworkOnlyDir expect=fails
- Formal: quint spec/quint/lostwork.qnt lostIsSaid main=lostworkOnlyReports expect=fails
- Verify: test TestSharedPoolJobWhoseFilesAreGoneSaysSo
- Verify: test TestSharedPoolAgentJobArtifactsAreCollected
- Verify: test TestSharedPoolArtifactsSurviveACallerThatHangsUp
- Implementation: internal/dispatch/shared_artifacts.go
- Implementation: internal/dispatch/service.go
- Test-source: internal/dispatch/shared_artifacts_test.go

#### Scenario: An agent job ends on a VM whose disk is full

- **WHEN** Nomad deletes the job's directory the moment it ends, before grove reads `./artifacts`
- **THEN** the job stays a success, its artifacts list is empty and `artifactsError` says the VM deleted its files

#### Scenario: The client that first sees a job ended disconnects

- **WHEN** a status request finds the job ended and its client hangs up while grove copies `./artifacts`
- **THEN** the copy finishes and the job lists its files

### Requirement: A3 A log read in pieces is complete

Each line of a job's NDJSON log SHALL carry its offset in its own stream, and a reader that resumes each
stream from that offset SHALL get every line once, in whatever order a request reads the two streams.

- Formal: quint spec/quint/logresume.qnt complete main=logresumeFixed
- Formal: quint spec/quint/logresume.qnt complete main=logresumeBefore expect=fails
- Formal: quint spec/quint/logresume.qnt neverTwice main=logresumeBefore expect=fails
- Formal: quint spec/quint/logresume.qnt nothingMissed main=logresumeBefore expect=fails
- Verify: test TestJobLogs_NDJSON_EachStreamResumesOnItsOwn
- Implementation: internal/server/handlers_jobs.go
- Test-source: internal/server/handlers_jobs_test.go

#### Scenario: A new stdout line is read before old stderr lines

- **WHEN** a second request reads the agent's final stdout line before the stderr lines already sent
- **THEN** the reader gets that line, and no stderr line again

## MODIFIED Requirements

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

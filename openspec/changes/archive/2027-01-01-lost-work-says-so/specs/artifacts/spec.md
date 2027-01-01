## ADDED Requirements

### Requirement: A2 A job whose artifacts are lost says so

When a shared-pool build or agent job ends and grove cannot copy its `./artifacts`, the job SHALL say
why in `artifactsError`, and SHALL NOT read like a job that left nothing. A copy that failed for any
other reason than deleted files SHALL be tried three times.

- Formal: quint spec/quint/lostwork.qnt honest main=lostworkFixed
- Formal: quint spec/quint/lostwork.qnt honest main=lostworkBefore expect=fails
- Formal: quint spec/quint/lostwork.qnt lostIsSaid main=lostworkBefore expect=fails
- Formal: quint spec/quint/lostwork.qnt lostIsSaid main=lostworkOnlyDir expect=fails
- Formal: quint spec/quint/lostwork.qnt lostIsSaid main=lostworkOnlyReports expect=fails
- Verify: test TestSharedPoolJobWhoseFilesAreGoneSaysSo
- Verify: test TestSharedPoolAgentJobArtifactsAreCollected
- Implementation: internal/dispatch/shared_artifacts.go
- Test-source: internal/dispatch/shared_artifacts_test.go

#### Scenario: An agent job ends on a VM whose disk is full

- **WHEN** Nomad deletes the job's directory the moment it ends, before grove reads `./artifacts`
- **THEN** the job stays a success, its artifacts list is empty and `artifactsError` says the VM deleted its files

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

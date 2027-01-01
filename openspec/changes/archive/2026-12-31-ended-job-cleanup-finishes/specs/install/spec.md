## MODIFIED Requirements

### Requirement: I10 A shared VM keeps ended jobs' logs

A shared VM's Nomad client SHALL keep the newest ended jobs' logs until the VM's disk is 95% full, not
Nomad's default 80%, which a VM's image and caches can pass on their own. A job that ends SHALL leave
only its `./artifacts` and its log in its allocation: its checkout, build output and temp files SHALL be
deleted, also when another job starts in the VM meanwhile, and that SHALL NOT change the job's exit code.

- Formal: quint spec/quint/vmlogs.qnt safe main=vmlogsFixed
- Formal: quint spec/quint/vmlogs.qnt safe main=vmlogsBefore expect=fails
- Formal: quint spec/quint/vmlogs.qnt newestLogsKept main=vmlogsBefore expect=fails
- Formal: quint spec/quint/vmlogs.qnt newestLogsKept main=vmlogsOnlyThreshold expect=fails
- Formal: quint spec/quint/vmlogs.qnt newestLogsKept main=vmlogsOnlyCleaned expect=fails
- Verify: test TestBuildStartupScript_KeepsEndedJobsLogs
- Verify: test TestAnEndedJobLeavesOnlyItsArtifacts
- Verify: test TestAJobStartingDoesNotCutAnotherJobsCleanupShort
- Verify: test TestStreamLogsToStdout_SaysALogIsGone
- Implementation: internal/fleet/scripts.go
- Implementation: nomad/jobs/build.nomad.hcl
- Implementation: nomad/jobs/agent.nomad.hcl
- Implementation: nomad/jobs/shell.nomad.hcl
- Implementation: internal/cli/logs.go
- Implementation: internal/apiclient/apiclient.go
- Test-source: internal/fleet/scripts_test.go
- Test-source: nomad/jobs/macjobs_test.go
- Test-source: internal/cli/logs_test.go

#### Scenario: A test job ends on a Linux VM whose image fills 82% of its disk

- **WHEN** the job ends and somebody runs `grove logs` ten minutes later
- **THEN** they read the job's log

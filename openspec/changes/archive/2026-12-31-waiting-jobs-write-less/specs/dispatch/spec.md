## MODIFIED Requirements

### Requirement: H1 The job history is bounded

The job history SHALL drop a finished job's record once it ended 30 days ago, and the oldest
finished records beyond 5000, but SHALL NOT drop a record that is not terminal, one that ended
within PoisonMemory, or a refused submit's record while its sweep window is open. A write of the
history that fails part way SHALL NOT leave its partial copy on disk. Why and since when a queued job waits SHALL
NOT get the history rewritten more than every 30 seconds; every other change SHALL be written at once.

- Formal: none (an age and count filter over terminal records, taken under each job's lock; S24's model covers the records that stay)
- Verify: test TestExpireHistoryBoundsTheJobHistory
- Verify: test TestStorePersistRemovesItsPartialCopyOnFailure
- Verify: test TestStorePut_AWaitingJobDoesNotRewriteTheHistoryEachTime
- Verify: test TestStorePut_EveryOtherChangeIsWrittenAtOnce
- Verify: test TestStorePut_AFailedWriteIsTriedAgain
- Implementation: internal/dispatch/history.go
- Implementation: internal/dispatch/store.go
- Implementation: internal/dispatch/retention.go
- Test-source: internal/dispatch/history_test.go
- Test-source: internal/dispatch/store_test.go

#### Scenario: A control plane that ran jobs for months

- **WHEN** the reconcile sweep finds succeeded jobs that ended 40 days ago and a job still running for 60
- **THEN** the old succeeded records are gone from jobs.json and the running one stays

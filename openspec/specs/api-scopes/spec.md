# API credential scopes

## Purpose

Every API route requires a scope, decided by one function (requiredScope). The Lean
transcription is checked against the Go one on 24,860 method and path pairs.

## Requirements

### Requirement: S5 broker-credential-is-narrow

Grove SHALL ensure that a broker credential reaches only GET /broker/entries.

#### Scenario: Broker attempts dispatch

- **WHEN** a broker credential requests job submission
- **THEN** Grove denies access

S5. Attacker C. Proved for every path.

- Formal: lean spec/lean/Grove/Auth.lean Grove.Auth.S5_broker_only_entries
- Implementation: internal/server/auth.go
- Test-source: internal/server/spec_conformance_test.go
- Verify: test TestSpec_RequiredScopeMatchesLean

### Requirement: S6 snooze-scope-is-narrow

Grove SHALL ensure that a worker:snooze:{worker} credential reaches only
/workers/{worker}/snooze and /workers/{worker}/wake.

#### Scenario: Another worker

- **WHEN** a snooze credential for worker A requests a wake for worker B
- **THEN** Grove denies access

S6. Attacker C. Proved for every path and worker name.

- Formal: lean spec/lean/Grove/Auth.lean Grove.Auth.S6_snooze_scope_only_its_worker
- Implementation: internal/server/auth.go
- Test-source: internal/server/handlers_snooze_test.go
- Verify: test TestSnooze_ScopeHolderCanSnoozeOwnWorkerOnly

### Requirement: S7 scope-boundaries

Grove SHALL ensure that read can't submit, cancel or re-key a job; plain dispatch can't run a
shell job; access, secrets, GitHub, registry pull credentials, VMs, workers, and join approval
and denial are operator-only.

#### Scenario: Read-only caller

- **WHEN** a read credential attempts to cancel a job
- **THEN** Grove denies access

S7. Attackers C and J. Proved for every route with any parameters.

- Formal: lean spec/lean/Grove/Auth.lean Grove.Auth.S7_operator_routes_need_operator
- Formal: lean spec/lean/Grove/Auth.lean Grove.Auth.S7_read_cannot_dispatch
- Formal: lean spec/lean/Grove/Auth.lean Grove.Auth.S7_dispatch_cannot_shell
- Implementation: internal/server/auth.go
- Test-source: internal/server/spec_conformance_test.go
- Verify: test TestSpec_RequiredScopeMatchesLean
- Verify: test TestSpec_NoSpellingOfAnOperatorRouteGetsPastAuth

### Requirement: S5b cutoff-scope-is-narrow

Grove SHALL ensure that an emergency:cutoff credential reaches only /emergency/cutoff.

#### Scenario: Cutoff credential used elsewhere

- **WHEN** a cutoff credential requests the worker list
- **THEN** Grove denies access

S5b. The dashboard can read and trigger the cutoff.

- Formal: lean spec/lean/Grove/Auth.lean Grove.Auth.S5b_cutoff_only_cutoff
- Implementation: internal/server/auth.go
- Test-source: internal/server/handlers_cutoff_test.go
- Verify: test TestCutoff_ScopeReachesOnlyTheCutoff

# api-scopes Specification

## Purpose

Every API route requires a scope, decided by one function (requiredScope). The Lean transcription
is compared with the Go one on 28,940 method and path pairs.

## Requirements

### Requirement: S5 A broker credential is narrow

A broker credential SHALL reach only GET /broker/entries.

- Invariant: yes
- Formal: lean spec/lean/Grove/Auth.lean Grove.Auth.S5_broker_only_entries
- Verify: test TestSpec_RequiredScopeMatchesLean
- Implementation: internal/server/auth.go
- Implementation: internal/server/handlers_broker.go
- Test-source: internal/server/spec_conformance_test.go

#### Scenario: A broker credential asks for jobs

- **WHEN** a broker-scoped credential requests GET /jobs
- **THEN** the request is refused

### Requirement: S5b A cutoff credential is narrow

An emergency:cutoff credential SHALL reach only /emergency/cutoff.

- Invariant: yes
- Formal: lean spec/lean/Grove/Auth.lean Grove.Auth.S5b_cutoff_only_cutoff
- Verify: test TestSpec_RequiredScopeMatchesLean
- Implementation: internal/server/auth.go
- Implementation: internal/server/handlers_cutoff.go
- Test-source: internal/server/spec_conformance_test.go

#### Scenario: A dashboard credential asks for the fleet

- **WHEN** an emergency:cutoff credential requests GET /fleet
- **THEN** the request is refused

### Requirement: S6 A snooze scope is narrow

A worker:snooze:<w> credential SHALL reach only /workers/<w>/snooze and /workers/<w>/wake.

- Invariant: yes
- Formal: lean spec/lean/Grove/Auth.lean Grove.Auth.S6_snooze_scope_only_its_worker
- Verify: test TestSpec_RequiredScopeMatchesLean
- Implementation: internal/server/auth.go
- Implementation: internal/server/handlers_snooze.go
- Test-source: internal/server/spec_conformance_test.go

#### Scenario: Another worker's snooze

- **WHEN** a worker:snooze:a credential requests /workers/b/snooze
- **THEN** the request is refused

### Requirement: S7 Scope boundaries hold

A read credential SHALL NOT submit, cancel or re-key a job, a plain dispatch credential SHALL NOT
run a shell job, and access, secrets, GitHub, registry pull credentials, VMs, workers and join
approval SHALL be operator-only, and so SHALL /private/, which hands a private job's key to its
runner.

- Invariant: yes
- Formal: lean spec/lean/Grove/Auth.lean Grove.Auth.S7_operator_routes_need_operator
- Formal: lean spec/lean/Grove/Auth.lean Grove.Auth.route_private
- Formal: lean spec/lean/Grove/Auth.lean Grove.Auth.S7_read_cannot_dispatch
- Formal: lean spec/lean/Grove/Auth.lean Grove.Auth.S7_dispatch_cannot_shell
- Verify: test TestSpec_RequiredScopeMatchesLean
- Verify: test TestSpec_NoSpellingOfAnOperatorRouteGetsPastAuth
- Implementation: internal/server/auth.go
- Implementation: internal/server/server.go
- Test-source: internal/server/spec_conformance_test.go

#### Scenario: A hostile spelling of an operator route

- **WHEN** a non-operator credential requests an operator route with an escaped or doubled path
- **THEN** the request is refused

### Requirement: S28 A local socket answers only its own users

A Unix socket grove listens on SHALL close, unread, a connection from any user the kernel does not
report as one of those allowed, whatever the file's mode, and SHALL replace only a stale socket, never
another file. A request on the API's socket SHALL still need a bearer token.

- Verify: test TestListen_OnlyAllowedUsersConnect
- Verify: test TestListen_ReplacesOnlyAStaleSocket
- Verify: test TestLocalSocketNeedsAToken
- Implementation: internal/localsock/localsock.go
- Implementation: internal/localsock/peer_darwin.go
- Implementation: internal/localsock/peer_linux.go
- Implementation: internal/localsock/peer_other.go
- Implementation: internal/server/localsock.go
- Implementation: internal/cli/serve.go
- Test-source: internal/localsock/localsock_test.go
- Test-source: internal/server/localsock_test.go

#### Scenario: Another account on the Mac connects

- **WHEN** a user who is not allowed opens the socket
- **THEN** the connection is closed before any request is read

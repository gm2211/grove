## MODIFIED Requirements

### Requirement: S7 Scope boundaries hold

A read credential SHALL NOT submit, cancel or re-key a job, a plain dispatch credential SHALL NOT
run a shell job, and access, secrets, GitHub, registry pull credentials, VMs, workers and join
approval SHALL be operator-only, and so SHALL /private/, which hands a private job's key to its
runner.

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

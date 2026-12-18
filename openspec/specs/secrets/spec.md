# secrets Specification

## Purpose

Each secret grove handles has one allowed destination, and reaches a job only through that dispatch's payload.

## Requirements

### Requirement: S10 Secrets reach one place

Job secrets, the private-repo token, the registry pull login, broker credentials and node keys SHALL
reach only their allowed destinations, never argv, a log, an API response, the job record or a VM
spec. Named secrets and the private-repo token SHALL travel only in the dispatch payload, never
dispatch meta.

- Formal: none (taint flow is checked by the five CodeQL queries in spec/codeql, run by spec/check.sh)
- Verify: test TestSubmit_NamedSecretsTravelOnlyInThePayload
- Verify: test TestRedispatch_KeepsSecretsInThePayload
- Verify: test TestRedispatch_MovesAnOlderDispatchsSecretsOutOfMeta
- Implementation: internal/dispatch/payload.go
- Implementation: internal/dispatch/credentials.go
- Implementation: internal/secrets/secrets.go
- Implementation: internal/gitauth/gitauth.go
- Test-source: internal/dispatch/secrets_test.go

#### Scenario: A job names a secret

- **WHEN** a job that names a secret is dispatched
- **THEN** the value is in the payload and absent from env_json, every other meta key and the stored
  request

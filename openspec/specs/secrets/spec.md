# Where secrets may go

## Purpose

Restrict how Grove transports job secrets, tokens and node credentials.

## Requirements

### Requirement: S10 secrets-reach-one-place

Grove SHALL restrict job secrets, private-repo tokens, registry logins, broker credentials
and node keys to their approved destinations in spec/README.md. The registry login may reach
the bound worker through the authorized broker poll. Secrets must stay out of argv, logs,
unrelated API responses, job records and VM specs.

#### Scenario: Job with named secrets

- **WHEN** a caller submits a job with named secrets
- **THEN** their values travel in the payload and stay out of dispatch metadata

S10. Attackers J and C. Five CodeQL taint queries find no flow, and a coverage query finds each
secret at its allowed destination (spec/codeql). Named secrets and the private-repo token travel
in the dispatch payload; dispatch meta (env_json included) is a leak sink for both.

- Formal: none (CodeQL checks data flow in spec/check.sh)
- Implementation: internal/dispatch/service.go
- Test-source: internal/dispatch/secrets_test.go
- Verify: test TestSubmit_NamedSecretsTravelOnlyInThePayload
- Verify: test TestRedispatch_KeepsSecretsInThePayload

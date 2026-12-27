# ui Specification

## Purpose

How the web UI in ui/ reaches the grove server and handles the operator token it stores.

## Requirements

### Requirement: U1 The operator token travels only in the Authorization header

The server SHALL authenticate an API request by the token in its Authorization header only, never
by a token in the URL. In the UI, only ui/src/api/client.ts SHALL make requests to the server and
read the stored token, and it SHALL send the token in the Authorization header.

- Formal: none (a structural property of the UI's imports and calls, enforced by ESLint rules in ui/eslint.config.js with fixtures in ui/scripts/lint-rules.mjs; the server side is a request test)
- Verify: test TestAuth_TokenInTheURLIsNeverAccepted
- Implementation: ui/src/api/client.ts
- Implementation: internal/server/auth.go
- Test-source: internal/server/auth_header_only_test.go
- Test-source: ui/scripts/lint-rules.mjs

#### Scenario: A page streams a job's log

- **WHEN** a page needs a job's live log
- **THEN** it calls streamJobLogs in ui/src/api/client.ts, which sends the token in the Authorization header, not in the stream's URL

#### Scenario: A token in the query string

- **WHEN** a request to /api/v1 carries the operator token only as `?token=`
- **THEN** the server answers 401

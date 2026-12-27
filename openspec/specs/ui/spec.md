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
- Implementation: ui/eslint.config.js
- Test-source: internal/server/auth_header_only_test.go
- Implementation: ui/scripts/lint-rules.mjs

#### Scenario: A page streams a job's log

- **WHEN** a page needs a job's live log
- **THEN** it calls streamJobLogs in ui/src/api/client.ts, which sends the token in the Authorization header, not in the stream's URL

#### Scenario: A token in the query string

- **WHEN** a request to /api/v1 carries the operator token only as `?token=`
- **THEN** the server answers 401

### Requirement: U2 One status has one tone everywhere

Every page and component SHALL colour a job, worker, VM or attempt status through ui/src/lib/tone.ts,
which maps each known status to one tone and any other status to grey.

- Formal: none (a lookup table; the unit tests read every entry)
- Verify: test U2 every job, worker and VM status maps to its documented tone
- Verify: test U2 an unknown or missing status is grey
- Implementation: ui/src/lib/tone.ts
- Implementation: ui/src/components/StatusPill.tsx
- Implementation: ui/src/pages/JobDetail.tsx
- Implementation: ui/src/pages/Jobs.tsx
- Test-source: ui/src/lib/tone.test.ts

#### Scenario: A status the UI does not know

- **WHEN** the server reports a status that tone.ts has no entry for
- **THEN** the UI shows it grey, as nothing happening, never as healthy

### Requirement: U3 The map says when grove or Tailscale trails the latest

The map's detail panel SHALL say when a machine's Tailscale has a newer release or a failed update,
and when a worker's grove is behind the control plane, comparing release versions numerically.

- Formal: none (string formatting over reported versions; the unit tests cover each case)
- Verify: test U3 olderVersion compares release versions numerically
- Verify: test U3 tailscaleFact names an available update and a failed one
- Verify: test U3 groveFact says a worker is behind the control plane
- Implementation: ui/src/lib/facts.ts
- Implementation: ui/src/components/MapDetail.tsx
- Test-source: ui/src/lib/facts.test.ts

#### Scenario: A double-digit patch release

- **WHEN** a worker runs 0.1.9 and 0.1.10 is the latest
- **THEN** the panel says 0.1.10 is available

### Requirement: U4 A job's log shows only that job's lines

The log viewer SHALL start over when it switches to another job, SHALL ignore anything a previous
job's stream still delivers, and SHALL open no stream while disabled.

- Formal: none (React state over one stream; the hook tests drive the stream's callbacks)
- Verify: test U4 switching jobs clears the log and ignores lines from the previous stream
- Verify: test U4 a disabled log opens no stream
- Implementation: ui/src/lib/useJobLog.ts
- Implementation: ui/src/components/LogViewer.tsx
- Test-source: ui/src/lib/useJobLog.test.ts

#### Scenario: A late line from the previous job

- **WHEN** the operator opens job B while job A's stream delivers one more line
- **THEN** the log shows only job B's lines

### Requirement: U5 Times on screen are measured to when their data was fetched

Elapsed, waiting and expiry times on the map and the pending joins list SHALL be measured to the time
the data on screen was fetched, so a re-render alone never changes them.

- Formal: none (arithmetic over timestamps; the unit test pins the clock elsewhere)
- Verify: test U5 elapsed, waiting and expiry times are measured to the fetch time
- Implementation: ui/src/lib/format.ts
- Implementation: ui/src/pages/Map.tsx
- Implementation: ui/src/components/PendingJoins.tsx
- Test-source: ui/src/lib/format.test.ts

#### Scenario: A refetch fails

- **WHEN** the fleet stops answering and the page re-renders
- **THEN** the times stay those of the last data shown rather than advancing as if it were fresh

### Requirement: U6 grove serves its own UI build with only its own scripts allowed

grove SHALL serve the UI that ui/'s Vite build writes into internal/server/dist and embeds, and every
UI response SHALL carry a Content Security Policy that lets only same-origin scripts and styles run,
because the UI keeps its bearer token in localStorage.

- Formal: none (HTTP headers on static responses; the handler tests read them)
- Verify: test TestUIHandler_SetsSecurityHeaders
- Verify: test TestUINotBuiltPage_HasNoInlineStyleOrScript
- Implementation: internal/server/ui.go
- Implementation: ui/vite.config.ts
- Test-source: internal/server/ui_test.go

#### Scenario: A fresh clone without a UI build

- **WHEN** grove is built before `make ui` ran
- **THEN** it serves a placeholder page with no inline script or style, under the same policy

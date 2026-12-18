# orchard Specification

## Purpose

grove's Orchard client: the worker accounts it creates and the commands it runs in VMs.

## Requirements

### Requirement: O1 An exec without an exit status is not a success

An exec in a VM whose stream closes without an exit frame, or whose exit frame carries no code,
SHALL be reported as an error, never as exit 0.

- Formal: none (one decision over the frames of a closed stream; the test serves both cases from a fake Orchard)
- Verify: test TestExecSession_StreamClosedWithoutExitIsNotSuccess
- Implementation: internal/orchard/client.go
- Implementation: internal/orchard/orchard.go
- Test-source: internal/orchard/exec_test.go

#### Scenario: The stream closes mid-command

- **WHEN** Orchard closes the exec stream after some output and no exit frame
- **THEN** Wait returns ErrExecNoExitStatus

### Requirement: O2 A worker's Orchard account is bound to it and minimal

The Orchard account grove creates for a worker SHALL be bound to that worker's exact name and SHALL
hold only the compute write and compute connect roles.

- Formal: none (a constructor with no state; the test checks its output for several names)
- Verify: test TestNewWorkerCredentialBindsExactWorkerNameAndMinimalRoles
- Implementation: internal/orchard/client.go
- Test-source: internal/orchard/worker_credential_test.go

#### Scenario: A long worker name

- **WHEN** a worker with a long dotted name joins
- **THEN** its account names exactly that worker and has two roles

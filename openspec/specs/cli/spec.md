# cli Specification

## Purpose

How the grove binary ends a command: its exit code and the one line of error it prints.

## Requirements

### Requirement: C1 A failed command exits non-zero and says why once

When a grove command fails, the binary SHALL exit 1 and print one `grove: <error>` line on stderr.
When the command already printed its own summary and asks for a specific exit code (cli.ExitError),
the binary SHALL exit with that code and print no `grove:` line.

- Formal: none (a process exit path with no state to model; the tests run the binary)
- Verify: test TestMain_FailedCommandPrintsOneGroveLineAndExitsOne
- Verify: test TestMain_ExitErrorExitsWithItsCodeAndNoGroveLine
- Implementation: cmd/grove/main.go
- Test-source: cmd/grove/main_test.go

#### Scenario: A followed job fails

- **WHEN** `grove dispatch --follow` prints the job's failure summary and returns ExitError with the job's exit code
- **THEN** grove exits with that code and adds no blank `grove:` line

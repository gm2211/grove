## ADDED Requirements

### Requirement: R12 One script runs every formal check

`scripts/check.sh` SHALL install its pinned tools and run every test, model, proof and query of
`spec/check.sh`, the UI tests and Specify's gate. A tool or check that can't run SHALL fail it.

- Verify: test TestCheck_RunsEveryFormalCheckAndSkipsNone
- Implementation: scripts/check.sh
- Implementation: spec/check.sh
- Test-source: scripts/merge_hook_test.go

#### Scenario: The model checker is missing

- **WHEN** a Mac without Quint, Lean or CodeQL runs scripts/check.sh and a download fails
- **THEN** the check fails and the pull request does not merge

### Requirement: R13 Agents leave merging to Argos

The repository's Claude Code hook SHALL refuse a command that merges a pull request or pushes to
`main`, and SHALL let every other command through. Argos merges once its checks pass.

- Verify: test TestMergeHook_RefusesOnlyDirectMerges
- Implementation: .claude/hooks/merge-through-argos.sh
- Test-source: scripts/merge_hook_test.go

#### Scenario: An agent tries to merge

- **WHEN** an agent runs `gh pr merge` in this repository
- **THEN** the hook blocks the command and says how to ask Argos for the merge

## MODIFIED Requirements

### Requirement: R11 One script lints every language the repository has

scripts/lint-all.sh SHALL run a marker-fenced section for each of Go, TypeScript, JavaScript, Python and
Swift (golangci-lint, eslint with eslint.config.mjs, ruff, swiftlint with .swiftlint.yml) and exit non-zero when any linter reports a problem.

- Verify: test TestLintAllMarkersAndFailureExit
- Implementation: scripts/lint-all.sh
- Implementation: eslint.config.mjs
- Implementation: .swiftlint.yml
- Test-source: scripts/lint_all_test.go

#### Scenario: A linter finds a problem

- **WHEN** one linter exits non-zero
- **THEN** scripts/lint-all.sh exits non-zero

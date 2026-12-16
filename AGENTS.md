<!-- specify:begin:formal-workflow -->
## Formal properties (Specify)

Use `./formal/specify capabilities` and `./formal/specify guide` for current commands and examples.
Run `./formal/specify discover` to inventory existing evidence and `./formal/specify status` to choose one gap.
Run `./formal/specify investigate --deep` to examine a suspected bug. Confirm intent, reproduce the
counterexample through a production caller and keep a passing control. Preview
`./formal/specify capture --input finding.json` before writing a proposal. Review changed paths with
`./formal/specify drift`.

For an offline HTML walkthrough, run `./formal/specify investigate --walkthrough --deep`.
Trace one user action through requirements, callers and counterexamples. Cite sources, distinguish
declared checks from results and flag evidence gaps.

Use `./formal/specify guide --workflow design` to review contrasting examples, decisions and open questions.
Save Markdown drafts with `./formal/specify design --area <area> --change <name> --save`. Propose them
for review before accepting an agreed revision with its decision source.

Review inferred properties with the owner. Update OpenSpec requirements before changing behavior.
Use `./formal/specify impact --base origin/main` with the project's target branch to find affected
requirements. Link production callers with `Implementation:`, native harnesses with `Test-source:`,
imported contracts with `Dependency:` and tests with `Verify: test`. Attach checked `Evidence:`
for `conform`, `refine` or `mutate`. Include a matching OpenSpec delta in the same diff when
changing intent, selectors, bounds or bindings. A `Formal: none` waiver still needs a named
passing test. Never introduce a verification exemption to silence a finding.
For positive Quint properties include a negative case with `expect=fails`.
Distinguish observed results from hypothetical counterexamples. Run native tests to refresh reports.
Regenerate configured receipts with `./formal/specify receipt` after fresh runs.

Run `./formal/specify gate` before finishing. Review link changes before refreshing the lock.
Report proof scope, model checks, implementation tests and remaining gaps separately.
Use `./formal/specify doctor` to check installation drift.
<!-- specify:end:formal-workflow -->

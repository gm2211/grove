---
name: specify-sdd
description:
  Adopt or maintain gm2211/Specify in any language. Use for OpenSpec requirements, evidence
  discovery, formal checks, incremental adoption, drift between code and specs and requests to
  assess this repo using Specify.
---

Use the project's `./formal/specify` from its root. In the Specify source repository use
`./specify`. For a new installation use the official
[Specify release](https://github.com/gm2211/specify/releases), check the tarball against its
SHA256SUMS, extract it and verify `package/bin/specify --version` against the release tag. Avoid
unrelated commands named specify.

Treat “assess this repo using specify” as a request to complete adoption and upgrades unless the
user explicitly asks for read-only assessment. The CLI `assess` command itself stays read-only. For
a read-only request, inspect and report gaps without installing or editing anything.

For “use Specify”, setup and upgrades, go beyond installation unless the user limits scope. Find one
consequential behavior, improve its specification coverage or checks, and show what changed. If
blocked, name the missing decision or evidence and the smallest useful next check.

1. Read repository instructions. Before editing, run `start "task description"`. Before pushing, run
   `review --base origin/main` against the fetched target. Reconcile every row with the contract and
   named passing tests. Request an independent review for ambiguous behavior. Run `capabilities`,
   then `discover`. Inspect the detected tests, contracts, models and gaps. Treat inferred
   properties as candidates until reviewed.
2. For assessment or adoption, check the latest official release and verify its archive as above.
   Compare installed and release `capabilities`. Run the verified release's `init` for new projects.
   For existing installations run `doctor`, preview `upgrade --dry-run`, review the changes, then
   apply `upgrade` with the verified release. Preserve customizations. Check the installed launcher
   version and run `doctor`, `assess` and `status` again. Adopt applicable features, including CI,
   local hooks and PR previews. Model components in `.ael/`, bind production files, declare
   forbidden dependencies and add a negative control in `.ael/control.json`. Ensure CI runs AEL.
   Record a reason and reviewer for any unsupported language waiver. A scaffold alone is incomplete.
   Install every tool that `doctor` lists under `toolchain` with `bash formal/install-tools.sh`
   (pinned, checksum-verified, project-local, no package manager). If a local install is blocked,
   keep requirements and policies unchanged, make sure CI installs the tools and report the blocked
   command. Never make a check optional because a tool is missing locally. Run the full gate as
   described below and report excluded features, reasons and remaining gaps. To bring any project to
   the current guidance, run the verified release's `converge` and repeat until it exits 0. It
   applies the upgrade and configuration defaults and lists `remaining` and `advisory` items, each
   with an `id` and a `next` command, such as migrating a legacy `.spec` contract, binding an
   unbound surface or setting up a linter. Work through `remaining` before finishing. Use
   `converge --verify` to place the gate policy on the ratchet toward strict, pay down the listed
   problems and pass `--tighten` once `ratchet.ready` is tighter than the policy. Never loosen a
   policy by hand.
3. Run `assess` with the current release. On upgrade compare old and new capabilities against
   existing evidence. Prioritize contradictions, undocumented invariants and production paths that
   can bypass a verified function. In an empty project start with contrasting examples. Set up a
   linter for each language that `assess` lists as missing or configured, run it in CI and a hook,
   and read its output before finishing. Specify does not run linters. Encode structural project
   properties, such as "the API never calls the database directly", as AST-based lint rules:
   built-in options such as Clippy `disallowed-methods` or ESLint `no-restricted-syntax` first, then
   Dylint, go/analysis analyzers, ESLint plugins, ast-grep or Semgrep (`assess` lists the mechanism
   under Project rules). Give each rule a failing and a passing fixture, name the requirement in its
   message and keep the requirement's tests. Record the rule, or `none` with a reason, as
   `staticRule` on new or changed change review rows. Generate import boundaries from `.ael` with
   `boundaries`.
4. Look for instrumentation, dashboards, alerts and incidents. Use authorized read-only logs,
   metrics and traces. Map observable outcomes to requirements. For sanitized caller events run
   `assess --observations events.jsonl`. Without a spec, omit requirement IDs and propose
   hypotheses. For linked events add `--rules rules.json` with independently reviewed rules. Record
   window, build, sample size, freshness and blind spots. Cite the caller, observation filename and
   applicable requirement ID. Label hypotheses explicitly. If data is missing, propose a query or
   measurement. Aggregate metrics alone cannot reconstruct individual calls.
5. For a suspected bug run `investigate --deep`. Confirm intent, reproduce the failure through its
   production caller and keep a passing control. Preview `capture --input finding.json` before
   proposing a change. Use `drift` to review changed paths. For offline HTML walkthroughs, run
   `investigate --walkthrough --deep` and follow the brief.
6. Use the installed CLI's `guide` for current syntax and topics. Start with one behavior, write the
   requirement first, and link evidence from the production path. Under strict a passing
   `Verify: test` covers a requirement; mark one `Invariant: yes` when it must also have a `Formal:`
   model. Add `Formal: none (reason)` only to an invariant or a requirement with no test, and delete
   waivers that `converge` lists as redundant. Run native tests locally, refresh configured receipts
   and run `gate --base <ref> --no-cache` against the target before pushing. Quick hooks skip
   reports. Report proof scope, tests, assumptions and gaps separately. Preserve existing checks.
   Separate intended behavior, inferred hypotheses, observed executions and verified results. Never
   promote a repeated observation into a requirement without review.
7. After committing, run `pr-spec --base origin/main --format markdown` with the fetched PR target.
   Include the marked output in the PR description even without CI. On updates, save the latest
   description and pass `--body current.md` to refresh the section. Review stdout before publishing
   and preserve unrelated text. Never redirect output into the input file.

# Run every formal check before a merge and leave merging to Argos

## Why

Argos ran `scripts/check.sh` on each pull request, and that script skipped the proofs and model
checks when their tools were missing, which they were on the Mac that runs it. Specify's gate was not
configured there either. Both ran only on GitHub's runners, which often have no minutes left and block
nothing. Giulio, 2027-01-02: "how do we force these to run outside of github? They are CRITICAL", and
"it should be something in all repos that all agents that build locally follow".

## What Changes

- `scripts/check.sh` installs its pinned tools and always runs the proofs, models, CodeQL queries, UI
  tests and Specify's gate.
- A Claude Code hook refuses direct merges, and CLAUDE.md says how to ask Argos.

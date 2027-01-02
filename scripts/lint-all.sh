#!/usr/bin/env bash
# Aggregate linters for languages this repo tracks. Exit nonzero if any linter reports findings.
# argos:lint-all v1
set -uo pipefail
cd "$(dirname "$0")/.." || exit 1

FAILED=0

# argos:lint:go begin
# Same pinned golangci-lint v2 as scripts/check.sh and CI (GROVE_GOLANGCI_LINT overrides).
golangci="${GROVE_GOLANGCI_LINT:-}"
if [ -z "$golangci" ]; then
  if command -v go >/dev/null 2>&1; then
    lintdir=$(mktemp -d)
    trap 'rm -rf "$lintdir"' EXIT
    if CGO_ENABLED=0 go -C tools/golangci-lint build -o "$lintdir/golangci-lint" github.com/golangci/golangci-lint/v2/cmd/golangci-lint; then
      golangci="$lintdir/golangci-lint"
    else
      # Like scripts/check.sh: a pinned linter that won't build is a failure, never a skip.
      echo "✖ could not build the pinned golangci-lint (tools/golangci-lint)"
      FAILED=1
    fi
  else
    echo "▶ golangci-lint skipped (go not installed)"
  fi
fi
if [ -n "$golangci" ]; then
  if ! "$golangci" run ./...; then
    echo "✖ golangci-lint findings"
    FAILED=1
  fi
fi
# argos:lint:go end

# The repo's eslint and typescript-eslint are ui/ dependencies (ui/eslint.config.js holds the rules).
UI_ESLINT="${GROVE_ESLINT:-$PWD/ui/node_modules/.bin/eslint}"

# argos:lint:typescript begin
if [ ! -x "$UI_ESLINT" ]; then
  echo "▶ eslint skipped for typescript (run npm ci in ui/)"
else
  if ! (cd ui && "$UI_ESLINT" . --max-warnings 0); then
    echo "✖ eslint findings"
    FAILED=1
  fi
fi
# argos:lint:typescript end

# argos:lint:javascript begin
# ui/'s JavaScript is covered by ui/eslint.config.js above; the root config covers JS outside ui/.
if [ ! -x "$UI_ESLINT" ]; then
  echo "▶ eslint skipped for javascript (run npm ci in ui/)"
else
  # Every tracked JavaScript file outside ui/ (eslint.config.mjs itself included, so the list is
  # never empty); outside a git checkout, the whole tree under the root config's ignores.
  if git rev-parse --is-inside-work-tree >/dev/null 2>&1; then
    js_lint() { git ls-files -z -- '*.js' '*.mjs' '*.cjs' '*.jsx' ':!:ui/**' |
      xargs -0 "$UI_ESLINT" --config eslint.config.mjs --max-warnings 0; }
  else
    js_lint() { "$UI_ESLINT" --config eslint.config.mjs --max-warnings 0 .; }
  fi
  if ! js_lint; then
    echo "✖ eslint findings"
    FAILED=1
  fi
fi
# argos:lint:javascript end

# argos:lint:python begin
if ! command -v ruff >/dev/null 2>&1; then
  echo "▶ ruff skipped (ruff not installed)"
else
  if ! ruff check .; then
    echo "✖ ruff findings"
    FAILED=1
  fi
fi
# argos:lint:python end

# argos:lint:swift begin
if ! command -v swiftlint >/dev/null 2>&1; then
  echo "▶ swiftlint skipped (swiftlint not installed)"
else
  if ! swiftlint lint --strict; then
    echo "✖ swiftlint findings"
    FAILED=1
  fi
fi
# argos:lint:swift end

exit $FAILED

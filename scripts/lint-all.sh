#!/usr/bin/env bash
# Aggregate linters for languages this repo tracks. Exit nonzero if any linter reports findings.
# argos:lint-all v1
set -uo pipefail
cd "$(dirname "$0")/.."

FAILED=0

# argos:lint:go begin
if ! command -v golangci-lint >/dev/null 2>&1; then
  echo "▶ golangci-lint skipped (golangci-lint not installed)"
else
  if ! golangci-lint run ./...; then
    echo "✖ golangci-lint findings"
    FAILED=1
  fi
fi
# argos:lint:go end

# argos:lint:typescript begin
if ! command -v npx >/dev/null 2>&1 || ! npx --no-install eslint --version >/dev/null 2>&1; then
  echo "▶ eslint skipped for typescript (eslint not installed)"
else
  if ! npx --no-install eslint .; then
    echo "✖ eslint findings"
    FAILED=1
  fi
fi
# argos:lint:typescript end

# argos:lint:javascript begin
if ! command -v npx >/dev/null 2>&1 || ! npx --no-install eslint --version >/dev/null 2>&1; then
  echo "▶ eslint skipped for javascript (eslint not installed)"
else
  if ! npx --no-install eslint .; then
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

exit $FAILED

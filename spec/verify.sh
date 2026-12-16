#!/usr/bin/env bash
# Run from a checkout with the Lean project built and both snooze trace sets generated.
set -euo pipefail
cd "$(dirname "$0")/.."
export GROVE_SPEC_BIN="$PWD/spec/lean/.lake/build/bin/grove-spec"
export GROVE_SNOOZE_TRACES="${1:?provide snooze trace directory}"
export LEAN_PATH="$PWD/spec/lean/.lake/build/lib/lean"
ELAN_TOOLCHAIN="$(cat spec/lean/lean-toolchain)"
export ELAN_TOOLCHAIN
# Keep full conformance coverage and run the linked native tests in their own packages.
tests=$(sed -n 's/^- Verify: test \(Test[a-zA-Z0-9_]*\)$/\1/p' openspec/specs/*/spec.md | sort -u | paste -sd '|' -)
test -n "$tests"
go test -count=1 -race -json ./internal/conformance | python3 spec/go-report.py > formal/conformance.tap
go test -count=1 -json -run "^($tests|TestSpec_.*|TestL6_.*)$" \
    ./internal/{server,fleet,dispatch,broker,nomadprobe} | python3 spec/go-report.py > formal/go.tap
./formal/specify gate --timeout-ms 300000 --format text --quint-bin "${QUINT:-quint}" "${@:2}"

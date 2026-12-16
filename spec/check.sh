#!/usr/bin/env bash
# Runs every model check, proof and query under spec/ and compares each result with what
# spec/README.md says it is. Exits non-zero if any result differs, in either direction: a property
# that should hold fails, or a "before" instance that should still show its bug stops failing (so
# the model no longer finds the bug it was written for).
#
# Needs: quint (npm @informalsystems/quint), TLA2TOOLS_JAR (tla2tools.jar), Java, lake (Lean
# 4.35.0), Go, Python 3 and the pinned formal/specify launcher. Set CODEQL for S10.
set -euo pipefail
cd "$(dirname "$0")"
spec=$PWD
QUINT=${QUINT:-quint}
: "${TLA2TOOLS_JAR:?set TLA2TOOLS_JAR to tla2tools.jar}"
export TLA2TOOLS_JAR

fail=0
row() { printf '%-4s %-22s %-34s %-6s %s\n' "$@"; }
row ID MODEL PROPERTY WANT GOT

# OpenSpec records the expected outcome of each TLC instance, including counterexamples.
# S5-S9 (S8: the lookup and header swap; its VM address binding is Go tests only): Lean checks every proof (a `sorry` would be an error here).
if grep -rn 'sorry' "$spec/lean/Grove" >/dev/null; then
	echo "spec/lean contains sorry" >&2
	fail=1
fi
(cd "$spec/lean" && lake build) || fail=1
row S5-9 lean "Grove.Auth/ArtifactPath/Broker" proved "$([ $fail = 0 ] && echo proved || echo FAILED)"

# Model-based conformance: sample traces of the fixed snooze model and replay each against the real
# code (TestSnoozeConformsToModel); then put each old bug back and require that the tests catch it.
traces=$(mktemp -d)
trap 'rm -rf "$traces"' EXIT
(cd "$spec/quint" &&
	"$QUINT" run snooze.qnt --backend=typescript --main=snoozeMBT --max-samples=500 --max-steps=40 \
		--n-traces=500 --seed=1 --out-itf="$traces/op_{seq}.itf.json" >/dev/null &&
	"$QUINT" run snooze.qnt --backend=typescript --main=snoozeMBTFresh --max-samples=500 --max-steps=40 \
		--n-traces=500 --seed=2 --out-itf="$traces/fresh_{seq}.itf.json" >/dev/null) || fail=1
n=$(find "$traces" -name '*.itf.json' | wc -l | tr -d ' ')
row L1-2 snooze.qnt "traces sampled for replay" 1000 "$n"
[ "$n" = 1000 ] || fail=1
QUINT="$QUINT" "$spec/verify.sh" "$traces" "$@" || fail=1
mut=$(python3 -B "$spec/mutants.py" "$spec/.." "$traces") || fail=1
echo "$mut"
killed=$(grep -c '^killed' <<<"$mut" || true)
total=$(python3 -B -c 'import importlib.util,sys; s=importlib.util.spec_from_file_location("m",sys.argv[1]); m=importlib.util.module_from_spec(s); s.loader.exec_module(m); print(len(m.MUTANTS))' "$spec/mutants.py")
row S1 mutants "old bugs caught by conformance" "$total/$total" "$killed/$total"
[ "$killed" = "$total" ] || fail=1

# S10: CodeQL taint queries. Each leak query must find nothing; the coverage query must find each
# of the five secrets at its one allowed destination (else the leak queries would be vacuous).
if [ -n "${CODEQL:-}" ]; then
	db=$(mktemp -d)/db
	(cd "$spec/.." && "$CODEQL" database create "$db" --language=go --source-root=. --command="go build ./..." >/dev/null)
	rows() {
		"$CODEQL" query run --database="$db" --output="$db/$1.bqrs" "$spec/codeql/$1.ql" >/dev/null
		"$CODEQL" bqrs decode --format=csv --no-titles "$db/$1.bqrs" | grep -c . || true
	}
	# What a query found, on stderr, when its count is not the expected one: a bare number
	# doesn't say which flow to fix.
	show() {
		"$CODEQL" bqrs decode --format=csv "$db/$1.bqrs" | head -40 >&2 || true
	}
	for q in JobSecretLeak RepoTokenLeak BrokerCredentialLeak NodeSecretLeak RegistryTokenLeak; do
		n=$(rows $q)
		row S10 codeql "$q" 0 "$n"
		[ "$n" = 0 ] || { fail=1; show $q; }
	done
	n=$(rows Coverage)
	row S10 codeql Coverage 5 "$n"
	[ "$n" = 5 ] || { fail=1; show Coverage; }
fi

exit $fail

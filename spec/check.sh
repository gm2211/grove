#!/usr/bin/env bash
# Runs every model check, proof and query under spec/ and compares each result with what
# spec/README.md says it is. Exits non-zero if any result differs, in either direction: a property
# that should hold fails, or a "before" instance that should still show its bug stops failing (so
# the model no longer finds the bug it was written for).
#
# Needs: quint (npm @informalsystems/quint), TLA2TOOLS_JAR (tla2tools.jar), Java, lake (Lean
# 4.35.0) and go. CODEQL, when set, also runs the S10 CodeQL queries; SPECIFY, when set (the
# gm2211/specify CLI: formal/specify, the pinned launcher; it needs ael on PATH), runs the gate
# over openspec/specs.
set -euo pipefail
cd "$(dirname "$0")"
spec=$PWD
QUINT=${QUINT:-quint}
: "${TLA2TOOLS_JAR:?set TLA2TOOLS_JAR to tla2tools.jar}"
export TLA2TOOLS_JAR

fail=0
row() { printf '%-4s %-22s %-34s %-6s %s\n' "$@"; }
row ID MODEL PROPERTY WANT GOT

# check <id> <file> <main module> invariant|temporal <property> holds|fails
check() {
	local id=$1 file=$2 main=$3 kind=$4 prop=$5 want=$6 out got
	out=$(cd "$spec/quint" && "$QUINT" verify "$file" --main="$main" --backend=tlc --"$kind"="$prop" 2>&1) || true
	if grep -q '\[ok\]' <<<"$out"; then
		got=holds
	elif grep -q '\[violation\]' <<<"$out"; then
		got=fails
	else
		got=error
		echo "$out" >&2
	fi
	row "$id" "$main" "$prop" "$want" "$got"
	[ "$got" = "$want" ] || fail=1
}

check S1  snooze.qnt   snoozeAll                invariant snoozedMeansPaused           holds
check S1  snooze.qnt   snoozeAllBefore          invariant snoozedMeansPaused           fails
check L1  snooze.qnt   snoozeResume             temporal  eventuallyWorkingAfterResume holds
check L1  snooze.qnt   snoozeResumeBefore       temporal  eventuallyWorkingAfterResume fails
check L2  snooze.qnt   snoozeAll                temporal  eventuallyConsistent         holds
check L2  snooze.qnt   snoozeAllBefore          temporal  eventuallyConsistent         fails
check L2  snooze.qnt   snoozeExpiryFailsBefore  temporal  eventuallyConsistent         fails
check S1  snooze.qnt   snoozeMBT                invariant snoozedMeansPaused           holds
check L2  snooze.qnt   snoozeMBT                temporal  eventuallyConsistent         holds
check L2  snooze.qnt   snoozeMBTFresh           temporal  eventuallyConsistent         holds
check L3  dispatch.qnt dispatchFixed            temporal  terminates                   holds
check L4  dispatch.qnt dispatchFixed            invariant neverFailedForSnooze         holds
check L4  dispatch.qnt dispatchFixed            invariant neverLost                    holds
check L4  dispatch.qnt dispatchFixed            temporal  runsAfterSnooze              holds
check L4  dispatch.qnt dispatchBuggy            invariant neverFailedForSnooze         fails
check L4  dispatch.qnt dispatchBuggy            temporal  runsAfterSnooze              fails
check L4  dispatch.qnt dispatchOperator         temporal  operatorPauseFailsFast       holds
check S2  attempts.qnt attemptsRetry            invariant accounting                   holds
check S2  attempts.qnt attemptsNoRetry          invariant accounting                   holds
check L5  attempts.qnt attemptsRetry            temporal  terminates                   holds
check L5  attempts.qnt attemptsNoRetry          temporal  terminates                   holds
check S23 reschedule.qnt rescheduleRetry        invariant accounting                   holds
check S23 reschedule.qnt rescheduleNoRetry      invariant accounting                   holds
check S23 reschedule.qnt reschedulePoisoned     invariant accounting                   holds
check S23 reschedule.qnt rescheduleNomadReplaces invariant atMostMaxRuns               fails
check S23 reschedule.qnt rescheduleBefore       invariant noUnwatchedRun               fails
check S23 reschedule.qnt rescheduleBefore       invariant atMostMaxRuns                fails
check S23 reschedule.qnt rescheduleBeforeNoRetry invariant endedMeansStopped           fails
check L11 reschedule.qnt rescheduleRetry        temporal  terminates                   holds
check L11 reschedule.qnt rescheduleNoRetry      temporal  terminates                   holds
check L11 reschedule.qnt reschedulePoisoned     temporal  terminates                   holds
check S24 lifecycle.qnt lifecycleFixed          invariant safe                         holds
check S24 lifecycle.qnt lifecycleFixedNoRetry   invariant safe                         holds
check S24 lifecycle.qnt lifecycleBefore         invariant oneLiveCopy                  fails
check S24 lifecycle.qnt lifecycleBefore         invariant noUnwatchedCopy              fails
check S24 lifecycle.qnt lifecycleBefore         invariant endIsFinal                   fails
check S24 lifecycle.qnt lifecycleBefore         invariant atMostMaxRuns                fails
check S24 lifecycle.qnt lifecycleBeforeAmbiguous invariant noUnwatchedCopy             fails
check S24 lifecycle.qnt lifecycleFixed          invariant neverRerun                   fails
check S24 lifecycle.qnt lifecycleFixed          invariant neverCanceled                fails
check S24 lifecycle.qnt lifecycleFixed          invariant refusedCopyNeverStopped      fails
check L12 lifecycle.qnt lifecycleFixed          temporal  settles                      holds
check L12 lifecycle.qnt lifecycleFixedNoRetry   temporal  settles                      holds
check L12 lifecycle.qnt lifecycleBefore         temporal  settles                      fails
check L7  fleet.qnt    fleetTTL                 invariant noJobOnRecyclingVM           holds
check L7  fleet.qnt    fleetTTL                 invariant drainedBeforeRecycle         holds
check L7  fleet.qnt    fleetTTL                 temporal  alwaysComesBack              holds
check L7  fleet.qnt    fleetTTLDrainDown        invariant noJobOnRecyclingVM           fails
check L10 fleet.qnt    fleetTTL                 temporal  unhealthyIsRebuilt           holds
check S3  enrol.qnt    identityFixed            invariant noForeignIdentity            holds
check S3  enrol.qnt    identityFixed            invariant noAttackerInProd             holds
check S3  enrol.qnt    identityBefore           invariant noForeignIdentity            fails
check S3  enrol.qnt    identityBefore           invariant noAttackerInProd             fails
check S3  enrol.qnt    identityFixed            invariant noAttackerInGPUPool          holds
check S3  enrol.qnt    identityBefore           invariant noAttackerInGPUPool          fails
check S4  enrol.qnt    identityFixed            invariant rollCallLeavesOnlyAccounted  holds
check S4  enrol.qnt    identityBefore           invariant rollCallLeavesOnlyAccounted  holds
check L8  enrol.qnt    certsTolerant            invariant neverExpires                 holds
check L8  enrol.qnt    certsTooManyFailures     invariant neverExpires                 fails
check L9  enrol.qnt    joinFixed                temporal  joins                        holds
check L9  enrol.qnt    joinBefore               temporal  joins                        fails

# Lean checks the model. Specify below audits the linked theorems' transitive axioms.
if grep -rn 'sorry' "$spec/lean/Grove" >/dev/null; then
	echo "spec/lean contains sorry" >&2
	fail=1
fi
(cd "$spec/lean" && lake build) || fail=1
row Lean lean "S5-S9 and S26-S31" proved "$([ $fail = 0 ] && echo proved || echo FAILED)"

# The Lean transcriptions against the Go code, and L6, L4, S1, L2 against the real packages.
export GROVE_SPEC_BIN="$spec/lean/.lake/build/bin/grove-spec"
(cd "$spec/.." && go test -count=1 -run 'TestSpec_|TestL6_|TestClaimAtomicAndPersistent|TestSlotsClaimSurvivesReleaseAndRestart' \
	./internal/server ./internal/fleet ./internal/dispatch ./internal/sandbox) || fail=1
# Model-based conformance: sample traces of the fixed snooze model and replay each against the real
# code (TestSnoozeConformsToModel); then put each old bug back and require that the tests catch it.
traces=$(mktemp -d)
(cd "$spec/quint" &&
	"$QUINT" run snooze.qnt --backend=typescript --main=snoozeMBT --max-samples=500 --max-steps=40 \
		--n-traces=500 --seed=1 --out-itf="$traces/op_{seq}.itf.json" >/dev/null &&
	"$QUINT" run snooze.qnt --backend=typescript --main=snoozeMBTFresh --max-samples=500 --max-steps=40 \
		--n-traces=500 --seed=2 --out-itf="$traces/fresh_{seq}.itf.json" >/dev/null) || fail=1
n=$(find "$traces" -name '*.itf.json' | wc -l | tr -d ' ')
row L1-2 snooze.qnt "traces sampled for replay" 1000 "$n"
[ "$n" = 1000 ] || fail=1
(cd "$spec/.." && GROVE_SNOOZE_TRACES="$traces" go test -count=1 -race ./internal/conformance) || fail=1
mut=$(python3 -B "$spec/mutants.py" "$spec/.." "$traces") || fail=1
echo "$mut"
killed=$(grep -c '^killed' <<<"$mut" || true)
total=$(python3 -B -c 'import importlib.util,sys; s=importlib.util.spec_from_file_location("m",sys.argv[1]); m=importlib.util.module_from_spec(s); s.loader.exec_module(m); print(len(m.MUTANTS))' "$spec/mutants.py")
row Go mutants "regressions caught by conformance" "$total/$total" "$killed/$total"
[ "$killed" = "$total" ] || fail=1

# openspec/specs: the properties as OpenSpec requirements, each linked to its models, theorems and
# Go tests. Specify's gate reruns the linked Quint checks (TLC) and Lean theorems, reads the Go
# tests' results from reports/junit.xml (written here, with the Lean binary and the sampled traces
# the conformance tests skip without), checks .ael's forbidden imports and compares the links with
# formal/specify.lock. SPECIFY_BASE names the ref the lock is compared with (CI: the PR's base);
# SPECIFY_CACHE, when set, lets the gate reuse passing results for unchanged models.
if [ -n "${SPECIFY:-}" ]; then
	mkdir -p "$spec/../reports"
	(cd "$spec/.." && GROVE_SNOOZE_TRACES="$traces" go test -count=1 -json \
		./internal/conformance ./internal/dispatch ./internal/sandbox ./internal/fleet ./internal/server \
		./internal/broker ./internal/nomadprobe ./nomad/jobs |
		python3 -B "$spec/gotest-junit.py" >reports/junit.xml) || fail=1
	gate=0
	cache=--no-cache
	[ -z "${SPECIFY_CACHE:-}" ] || cache=
	out=$(cd "$spec/.." && LEAN_PATH="$spec/lean/.lake/build/lib/lean" "$SPECIFY" gate $cache \
		--base "${SPECIFY_BASE:-HEAD}" --timeout-ms 600000 --format text 2>&1) || gate=$?
	[ "$gate" = 0 ] || echo "$out" >&2
	row Spec specify "gate (links, tests, AEL, lock)" open "$([ "$gate" = 0 ] && echo open || echo closed)"
	[ "$gate" = 0 ] || fail=1
fi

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

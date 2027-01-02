#!/usr/bin/env bash
# Runs every model check, proof and query under spec/ and compares each result with what
# spec/README.md says it is. Exits non-zero if any result differs, in either direction: a property
# that should hold fails, or a "before" instance that should still show its bug stops failing (so
# the model no longer finds the bug it was written for).
#
# Needs: quint (npm @informalsystems/quint), TLA2TOOLS_JAR (tla2tools.jar), Java, lake (Lean
# 4.35.0) and go. CODEQL, when set, also runs the S10 CodeQL queries. It writes reports/junit.xml,
# the Go test results Specify's gate reads (CI's formal job; locally
# `lake env formal/specify gate --base origin/main`).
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
check L3  dispatch.qnt dispatchRunForever       temporal  terminates                   fails
check L4  dispatch.qnt dispatchFixed            invariant neverFailedForSnooze         holds
check L4  dispatch.qnt dispatchFixed            invariant neverLost                    holds
check L4  dispatch.qnt dispatchClockRuns        invariant neverLost                    fails
check L4  dispatch.qnt dispatchFixed            temporal  runsAfterSnooze              holds
check L4  dispatch.qnt dispatchBuggy            invariant neverFailedForSnooze         fails
check L4  dispatch.qnt dispatchBuggy            temporal  runsAfterSnooze              fails
check L4  dispatch.qnt dispatchOperator         temporal  operatorPauseFailsFast       holds
check S2  attempts.qnt attemptsRetry            invariant accounting                   holds
check S2  attempts.qnt attemptsNoRetry          invariant accounting                   holds
check S2  attempts.qnt attemptsNoBudget         invariant accounting                   fails
check L5  attempts.qnt attemptsRetry            temporal  terminates                   holds
check L5  attempts.qnt attemptsNoRetry          temporal  terminates                   holds
check L5  attempts.qnt attemptsNoBudget         temporal  terminates                   fails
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
check L11 reschedule.qnt rescheduleNoBudget     temporal  terminates                   fails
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
check L7  fleet.qnt    fleetTTL                 invariant noJobCutByTTL                holds
check L7  fleet.qnt    fleetTTL                 temporal  alwaysComesBack              holds
check L7  fleet.qnt    fleetNoRecreate          temporal  alwaysComesBack              fails
check L7  fleet.qnt    fleetTTLOnly             invariant noJobCutByTTL                fails
check L7  fleet.qnt    fleetTTLBackstop         invariant noJobOnRecyclingVM           holds
check L7  fleet.qnt    fleetTTLBackstop         invariant drainedBeforeRecycle         holds
check L7  fleet.qnt    fleetTTLDrainDown        invariant noJobOnRecyclingVM           fails
check L10 fleet.qnt    fleetTTL                 temporal  unhealthyIsRebuilt           holds
check L10 fleet.qnt    fleetNoRebuild           temporal  unhealthyIsRebuilt           fails
check F7  fleet.qnt    vmDeleteFixed            invariant noDeleteUnderJob             holds
check F7  fleet.qnt    vmDeletePendingIdle      invariant noDeleteUnderJob             fails
check F7  fleet.qnt    vmDeleteNoGuardSpec      invariant noDeleteUnderJob             fails
check F7  fleet.qnt    vmDeleteNoGuardPause     invariant noDeleteUnderJob             fails
check F7  fleet.qnt    vmDeleteNoGuardShrink    invariant noDeleteUnderJob             fails
check F7  fleet.qnt    vmDeleteNoGuardSelector  invariant noDeleteUnderJob             fails
check F7  fleet.qnt    vmDeleteNoGuardRemoval   invariant noDeleteUnderJob             fails
check F7  fleet.qnt    vmDeleteNoGuardTTL       invariant noDeleteUnderJob             fails
check F7  fleet.qnt    vmDeleteNoGuardAutoscale invariant noDeleteUnderJob             fails
check S3  enrol.qnt    identityFixed            invariant noForeignIdentity            holds
check S3  enrol.qnt    identityFixed            invariant noAttackerInProd             holds
check S3  enrol.qnt    identityBefore           invariant noForeignIdentity            fails
check S3  enrol.qnt    identityBefore           invariant noAttackerInProd             fails
check S3  enrol.qnt    identityFixed            invariant noAttackerInGPUPool          holds
check S3  enrol.qnt    identityBefore           invariant noAttackerInGPUPool          fails
check S4  enrol.qnt    identityFixed            invariant rollCallLeavesOnlyAccounted  holds
check S4  enrol.qnt    identityBefore           invariant rollCallLeavesOnlyAccounted  holds
check S4  enrol.qnt    identityLaxRollCall      invariant rollCallLeavesOnlyAccounted  fails
check L8  enrol.qnt    certsTolerant            invariant neverExpires                 holds
check L8  enrol.qnt    certsTooManyFailures     invariant neverExpires                 fails
check L9  enrol.qnt    joinFixed                temporal  joins                        holds
check L9  enrol.qnt    joinBefore               temporal  joins                        fails
check I9  joblogs.qnt  joblogsFixed             invariant safe                         holds
check I9  joblogs.qnt  joblogsBefore            invariant newestLogsAlwaysKept         fails
check I9  joblogs.qnt  joblogsBefore            invariant neverCalledEmpty             fails
check I9  joblogs.qnt  joblogsUngated           invariant noJobCut                     fails
check I9  joblogs.qnt  joblogsUngated           invariant safe                         fails
check I10 vmlogs.qnt   vmlogsFixed              invariant safe                         holds
check I10 vmlogs.qnt   vmlogsBefore             invariant safe                         fails
check I10 vmlogs.qnt   vmlogsBefore             invariant newestLogsKept               fails
check I10 vmlogs.qnt   vmlogsOnlyThreshold      invariant newestLogsKept               fails
check I10 vmlogs.qnt   vmlogsOnlyCleaned        invariant newestLogsKept               fails
check A2  lostwork.qnt lostworkFixed            invariant honest                       holds
check A2  lostwork.qnt lostworkBefore           invariant honest                       fails
check A2  lostwork.qnt lostworkBefore           invariant lostIsSaid                   fails
check A2  lostwork.qnt lostworkOnlyDir          invariant lostIsSaid                   fails
check A2  lostwork.qnt lostworkOnlyReports      invariant lostIsSaid                   fails
check A3  logresume.qnt logresumeFixed           invariant complete                     holds
check A3  logresume.qnt logresumeBefore          invariant complete                     fails
check A3  logresume.qnt logresumeBefore          invariant neverTwice                   fails
check A3  logresume.qnt logresumeBefore          invariant nothingMissed                fails
check B2  handover.qnt handoverFixed            invariant safe                         holds
check B2  handover.qnt handoverBefore           invariant safe                         fails
check B2  handover.qnt handoverUnsealed         invariant noTokenLost                  fails

# S5-S9, S26-S27 (S8: the lookup and header swap; its VM address binding is Go tests only): Lean checks every proof
# (a `sorry` would be an error here). Specify's gate audits the linked theorems' transitive axioms.
if grep -rn 'sorry' "$spec/lean/Grove" >/dev/null; then
	echo "spec/lean contains sorry" >&2
	fail=1
fi
(cd "$spec/.." && lake build) || fail=1
row S5-9,S26-27 lean "Grove.Auth/ArtifactPath/Broker/PrivateJob" proved "$([ $fail = 0 ] && echo proved || echo FAILED)"

# The Lean decisions run as this binary; the Go tests below compare the real packages with it.
GROVE_SPEC_BIN="$(cd "$spec/.." && pwd)/.lake/build/bin/grove-spec"
export GROVE_SPEC_BIN
# Model-based conformance: sample traces of the fixed snooze model and replay each against the real
# code (TestSnoozeConformsToModel); then put each old bug back and require that the tests catch it.
scratch=$(mktemp -d)
trap 'rm -rf "$scratch"' EXIT
traces=$scratch/traces
mkdir "$traces"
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
row S1 mutants "old bugs caught by conformance" "$total/$total" "$killed/$total"
[ "$killed" = "$total" ] || fail=1

# The Lean transcriptions against the Go code (TestSpec_), L6, L4, S1, L2 and every other test an
# OpenSpec requirement names (openspec/specs, `Verify: test`), run with the Lean binary and the
# sampled traces they skip without. The results go to reports/junit.xml for Specify's gate, which
# reads test results and never runs tests; a failure is printed here too.
mkdir -p "$spec/../reports"
(cd "$spec/.." && GROVE_SNOOZE_TRACES="$traces" go test -count=1 -json \
	./internal/conformance ./internal/dispatch ./internal/sandbox ./internal/fleet ./internal/server \
	./internal/broker ./internal/cli ./internal/nomad ./internal/privatejob ./internal/nomadprobe ./internal/rollout ./internal/install ./internal/artifacts ./internal/orchard ./internal/ownerkey ./internal/lintrules ./nomad/jobs ./scripts ./images/formal-tools ./cmd/grove |
	python3 -B "$spec/gotest-junit.py" >reports/junit.xml) && linked=passed || linked=FAILED
row Go tests "linked packages, reports/junit.xml" passed "$linked"
[ "$linked" = passed ] || fail=1

# S10: CodeQL taint queries. Each leak query must find nothing; the coverage query must find each
# of the five secrets at its one allowed destination (else the leak queries would be vacuous).
if [ -n "${CODEQL:-}" ]; then
	db=$scratch/db
	# No version stamp: CodeQL runs the build as Intel code on a Mac, where go can then not start
	# git unless Rosetta is installed.
	(cd "$spec/.." && "$CODEQL" database create "$db" --language=go --source-root=. \
		--command="go build -buildvcs=false ./...") >"$scratch/codeql.log" 2>&1 || {
		tail -40 "$scratch/codeql.log" >&2
		exit 1
	}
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

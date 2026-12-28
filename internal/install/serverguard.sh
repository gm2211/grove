#!/bin/sh
# Runs `grove serve` for launchd or systemd, and puts back the last grove that stayed up when the
# one installed now cannot. Apart from grove on purpose: a grove that can't start can't help itself.
#   usage: server-guard.sh <grove> <state directory>
bin=$1
dir=$2
up_seconds=${GROVE_GUARD_UP_SECONDS:-120} # a start that lasts this long is no crash
max_crashes=3

child=
stopping=
# shellcheck disable=SC2329 # invoked by the trap below
stop() { stopping=1; [ -z "$child" ] || kill -TERM "$child" 2>/dev/null; }
trap stop TERM INT
trap '[ -z "$child" ] || kill -HUP "$child" 2>/dev/null' HUP

began=$(date +%s)
"$bin" serve &
child=$!
wait "$child"
code=$?
# A trapped signal ends `wait` early: wait on until grove itself is gone.
while kill -0 "$child" 2>/dev/null; do wait "$child"; code=$?; done

mkdir -p "$dir" && chmod 700 "$dir" || exit "$code"
# Asked to stop, or it ended itself to restart onto an update (SIGTERM, 143).
if [ -n "$stopping" ] || [ "$code" = 0 ] || [ "$code" = 143 ]; then
  rm -f "$dir/crashes"
  [ -n "$stopping" ] && exit 0
  exit "$code"
fi
if [ $(($(date +%s) - began)) -ge "$up_seconds" ]; then
  rm -f "$dir/crashes"
  exit "$code"
fi

crashes=$(cat "$dir/crashes" 2>/dev/null)
case $crashes in '' | *[!0-9]*) crashes=0 ;; esac
crashes=$((crashes + 1))
echo "$crashes" >"$dir/crashes"
[ "$crashes" -ge "$max_crashes" ] || exit "$code"

say() { echo "server-guard: $*" >&2; }
good=$dir/last-good
[ -x "$good" ] || { say "grove keeps crashing and no earlier version is kept here"; exit "$code"; }
bad=$("$bin" --version 2>/dev/null | awk '{print $NF}')
old=$("$good" --version 2>/dev/null | awk '{print $NF}')
[ -n "$old" ] && [ "$old" != "$bad" ] || { say "grove $bad keeps crashing, and it is the version kept here"; exit "$code"; }
if command -v shasum >/dev/null 2>&1; then sum=$(shasum -a 256 "$good"); else sum=$(sha256sum "$good"); fi
[ "${sum%% *}" = "$(cat "$dir/last-good.sha256" 2>/dev/null)" ] || { say "the kept grove $old is not the one that was recorded; not using it"; exit "$code"; }

# The version that crashes still says whether the old one is too old to be safe (exit 3). One that
# can't even answer that doesn't know, and going back is then the only way to run.
"$bin" may-go-back-to "$old" >/dev/null 2>&1
[ $? -ne 3 ] || { say "grove $old is older than the oldest version $bad allows; not going back"; exit "$code"; }

# Recorded first, so the updater never brings the bad version back.
echo "$bad" >"$dir/refused" || exit "$code"
if ! { cp -p "$good" "$bin.guard" && mv -f "$bin.guard" "$bin"; }; then
	rm -f "$bin.guard"
	exit "$code"
fi
rm -f "$dir/crashes"
say "grove $bad crashed $max_crashes times in a row; went back to $old"
exit "$code"

#!/usr/bin/env bash
# Checks that the previous release can load every file this one saves (internal/statecompat): that
# release is what a failed update goes back to. The TestStateCompat tests save with this tree's code,
# then run inside the previous release's source and load the same files with its code.
#
#   scripts/check-old-reads-new.sh [<tag>]     default: the latest release that is not this commit
#
# To change a saved format on purpose, first release a grove that reads both, then one that writes
# the new one.
set -euo pipefail
unset GIT_DIR GIT_WORK_TREE GIT_INDEX_FILE GIT_PREFIX GIT_COMMON_DIR
cd "$(dirname "$0")/.."

latest() { git tag --merged HEAD --no-contains HEAD --list 'v[0-9]*.[0-9]*.[0-9]*' --sort=-version:refname | grep -E '^v[0-9]+\.[0-9]+\.[0-9]+$' | head -1 || true; }
old=${1:-$(latest)}
[ -n "$old" ] || { git fetch -q --tags origin && old=$(latest); }
[ -n "$old" ] || { echo "no earlier release tag in this clone's history" >&2; exit 1; }

tmp=$(mktemp -d "${TMPDIR:-/tmp}/grove-compat-XXXXXX")
trap 'git worktree remove --force "$tmp/old" >/dev/null 2>&1; rm -rf "$tmp"' EXIT
mkdir "$tmp/state"
git worktree add -q --detach "$tmp/old" "$old"
mkdir -p "$tmp/old/internal/server/dist" && touch "$tmp/old/internal/server/dist/.keep" # the UI embed needs a file

rm -rf "$tmp/old/internal/statecompat"
cp -R internal/statecompat "$tmp/old/internal/"
new_pkgs=() old_pkgs=()
for f in $(git ls-files -co --exclude-standard 'internal/*/state_compat_test.go'); do
	pkg=$(dirname "$f")
	new_pkgs+=("./$pkg")
	[ -d "$tmp/old/$pkg" ] || continue # a package that release doesn't have: it never reads the file
	cp "$f" "$tmp/old/$f"
	old_pkgs+=("./$pkg")
done
[ ${#old_pkgs[@]} -gt 0 ] || { echo "no TestStateCompat found" >&2; exit 1; }

GROVE_STATECOMPAT_WRITE="$tmp/state" go test -count=1 -run '^TestStateCompat$' "${new_pkgs[@]}" >"$tmp/log" 2>&1 || { cat "$tmp/log"; exit 1; }
if ! (cd "$tmp/old" && GROVE_STATECOMPAT_READ="$tmp/state" go test -count=1 -run '^TestStateCompat$' "${old_pkgs[@]}") >"$tmp/log" 2>&1; then
	cat "$tmp/log"
	echo "grove $old can't read what this one saves, so going back to it would break (see this script's header)" >&2
	exit 1
fi
saved=0
for f in "$tmp/state"/*; do
	case $f in *.lock) ;; *) [ -e "$f" ] && saved=$((saved + 1)) ;; esac
done
echo "grove $old reads all $saved files this one saves"

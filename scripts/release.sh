#!/usr/bin/env bash
# Releases main's tip once scripts/check.sh passes on it here, without waiting for GitHub's CI: its
# macOS runners can take hours. It pushes the next patch tag and nothing else. GitHub still builds
# and signs the release (release.yml, on Linux runners): machines install only what carries that
# signature, so nothing built or signed on this Mac could ever reach them.
#
#   scripts/release.sh           check, then push the tag
#   scripts/release.sh --dry-run check, then say which tag it would push
#
# .github/scripts/next-release-tag.sh decides whether there is something to release, exactly as it
# does for autorelease.yml. Whichever of the two comes second finds the tag there and does nothing.
set -euo pipefail
dry=
case "${1:-}" in
--dry-run) dry=1 ;;
"") ;;
*) echo "usage: scripts/release.sh [--dry-run]" >&2; exit 2 ;;
esac
unset GIT_DIR GIT_WORK_TREE GIT_INDEX_FILE GIT_PREFIX GIT_COMMON_DIR
cd "$(dirname "$0")/.."

git fetch -q --tags origin main
sha=$(git rev-parse origin/main)
tree=$(mktemp -d "${TMPDIR:-/tmp}/grove-release-XXXXXX")
trap 'git worktree remove --force "$tree/grove" >/dev/null 2>&1; rm -rf "$tree"' EXIT
git worktree add -q --detach "$tree/grove" "$sha" # main as it is on GitHub, not what lies around here
cd "$tree/grove"

next() { .github/scripts/next-release-tag.sh "$sha" | sed -n 's/^tag=//p'; }
[ -n "$(next)" ] || exit 0
scripts/check.sh
git fetch -q --tags origin main # main may have moved, or the tag been pushed, while that ran
tag=$(next)
[ -n "$tag" ] || exit 0
if [ -n "$dry" ]; then
	echo "would push $tag at $sha"
	exit 0
fi
git push -q origin "$sha:refs/tags/$tag"
echo "pushed $tag at $sha; GitHub builds and signs the release now"

#!/usr/bin/env bash
# Makes the runner image images.yml pushed for a commit of main grove's default, by writing its
# digest into DefaultRunnerImage (internal/dispatch/nomadjobs.go). Commit the result: a push to the
# registry alone never changes what grove runs (docs/IMAGES.md "The default runner image").
#
#   scripts/pin-runner-image.sh [<commit>]    # default: the last commit on origin/main that changed the image
#
# Reads the public registry with no login, and changes nothing when the image isn't there yet.
set -euo pipefail
cd "$(dirname "$0")/.."

repo=gm2211/grove-runner
registry=${GROVE_RUNNER_REGISTRY:-https://ghcr.io}
target=internal/dispatch/nomadjobs.go
# What images.yml builds on.
paths=(images/runner images/formal-tools .github/workflows/images.yml)

if [ $# -eq 0 ] && [ "$(git rev-parse --is-shallow-repository)" = true ]; then
	echo "pin-runner-image: a shallow clone can't tell which commit changed the image; run git fetch --unshallow, or name the commit" >&2
	exit 2
fi
commit=${1:-$(git log -1 --first-parent --format=%H origin/main -- "${paths[@]}")}
[[ $commit =~ ^[0-9a-f]{40}$ ]] || { echo "pin-runner-image: '$commit' is not a full commit id" >&2; exit 2; }

token=$(curl -fsS "$registry/token?service=ghcr.io&scope=repository:$repo:pull" | jq -er .token)
digest=$(curl -fsSI -H "Authorization: Bearer $token" \
	-H 'Accept: application/vnd.oci.image.index.v1+json, application/vnd.docker.distribution.manifest.list.v2+json' \
	"$registry/v2/$repo/manifests/sha-$commit" |
	tr -d '\r' | awk 'tolower($1) == "docker-content-digest:" { print $2 }') || digest=""
[[ $digest =~ ^sha256:[0-9a-f]{64}$ ]] || {
	echo "pin-runner-image: no image for commit $commit yet; its images workflow is still running or failed" >&2
	exit 1
}

ref="ghcr.io/$repo@$digest"
if grep -qF "const DefaultRunnerImage = \"$ref\"" "$target"; then
	echo "DefaultRunnerImage is $ref already"
	exit 0
fi
tmp=$(mktemp)
trap 'rm -f "$tmp"' EXIT
sed -e "s|^const DefaultRunnerImage = \".*\"$|const DefaultRunnerImage = \"$ref\"|" \
	-e "s|^// pushed as sha-[0-9a-f]*[,.].*$|// pushed as sha-${commit:0:7}.|" "$target" >"$tmp"
grep -qF "const DefaultRunnerImage = \"$ref\"" "$tmp" || { echo "pin-runner-image: DefaultRunnerImage not found in $target" >&2; exit 1; }
cat "$tmp" >"$target"
echo "DefaultRunnerImage is now $ref (sha-${commit:0:7})"

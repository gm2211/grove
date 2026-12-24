#!/bin/bash
# Decide whether commit <sha> should be released, for autorelease.yml.
#
#   next-release-tag.sh <sha>
#
# Prints "tag=vX.Y.Z" (the latest v* tag with its patch number raised) when <sha> is the tip of
# origin/main and something a release ships changed since that tag, or that tag's release has no
# build provenance (GH_TOKEN and GITHUB_REPOSITORY set, gh installed); prints "tag=" otherwise, with
# the reason on stderr. Run in a full clone (tags and history).
set -euo pipefail

sha=${1:?usage: next-release-tag.sh <sha>}

# What a release is built from. Not docs, spec/, images/ or Formula/: the Formula commit that
# goreleaser pushes after a release must not cut another one. images/formal-tools is embedded in
# grove, but a change to it always brings a new DefaultRunnerImage (internal/) next, and that commit
# releases both.
paths=(cmd internal ui nomad scripts go.mod go.sum .goreleaser.yaml)

skip() { echo "autorelease: $1" >&2; echo "tag="; exit 0; }

# lacks_provenance <tag>: true only when GitHub definitely holds a release for <tag> whose
# checksums.txt has no build provenance attestation (release.yml's attest step failed after
# goreleaser published). grove's self-update refuses such a release, and it is the newest, so the
# fleet would stay where it is until some later change happened to cut another one. Anything
# unknown (no gh, no token, no release, an API error) is false: never cut a release on a guess.
lacks_provenance() {
  local tag=$1 digest out
  command -v gh >/dev/null 2>&1 || return 1
  [ -n "${GH_TOKEN:-}" ] && [ -n "${GITHUB_REPOSITORY:-}" ] || return 1
  digest=$(gh api "repos/$GITHUB_REPOSITORY/releases/tags/$tag" \
    --jq '.assets[] | select(.name == "checksums.txt") | .digest' 2>/dev/null) || return 1
  case "$digest" in sha256:*) ;; *) return 1 ;; esac
  if out=$(gh api "repos/$GITHUB_REPOSITORY/attestations/$digest" --jq '.attestations | length' 2>&1); then
    [ "$out" = "0" ]
    return
  fi
  case "$out" in *"HTTP 404"*) return 0 ;; esac
  return 1
}

tip=$(git rev-parse origin/main)
[ "$sha" = "$tip" ] || skip "$sha is not main's tip ($tip); the newer commit's run releases it"

latest=$(git tag --list 'v[0-9]*.[0-9]*.[0-9]*' --sort=-version:refname | grep -E '^v[0-9]+\.[0-9]+\.[0-9]+$' | head -1 || true)
[ -n "$latest" ] || skip "no vX.Y.Z tag to continue from; push the first one by hand"

git merge-base --is-ancestor "$latest" "$sha" || skip "$latest is not an ancestor of $sha"
if git diff --quiet "$latest" "$sha" -- "${paths[@]}"; then
  if lacks_provenance "$latest"; then
    echo "autorelease: $latest was published without build provenance, so no machine installs it; releasing the same code again" >&2
  else
    skip "nothing a release ships changed since $latest"
  fi
fi

IFS=. read -r major minor patch <<<"${latest#v}"
next="v$major.$minor.$((patch + 1))"
if git rev-parse -q --verify "refs/tags/$next" >/dev/null; then
  skip "$next already exists"
fi
echo "autorelease: $latest -> $next at $sha" >&2
echo "tag=$next"

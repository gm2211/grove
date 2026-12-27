#!/usr/bin/env bash
# Everything a change must pass before it is merged. Argos runs this on each pull request, on its own
# Mac, and posts the result as argos/validate; GitHub's runners are not needed for it. It uses the
# network only to fetch Go and npm packages, and writes only in this checkout and their caches.
#
# The proofs and model checks (spec/check.sh) run when their tools are installed. Where they are not,
# that is said at the end: they then run in GitHub's CI only.
set -uo pipefail
unset GIT_DIR GIT_WORK_TREE GIT_INDEX_FILE GIT_PREFIX GIT_COMMON_DIR
cd "$(dirname "$0")/.." || exit 1

if ! command -v go >/dev/null 2>&1; then
	for dir in "$HOME/.local/share/grove-build/go/bin" /opt/homebrew/bin /usr/local/go/bin; do
		[ -x "$dir/go" ] && PATH="$dir:$PATH" && break
	done
fi
for tool in go node npm; do
	command -v "$tool" >/dev/null 2>&1 || { echo "check.sh: $tool not found on PATH"; exit 127; }
done
export GOTOOLCHAIN="${GOTOOLCHAIN:-auto}"

failed=()
step() {
	local name=$1 start=$SECONDS
	shift
	echo "== $name"
	if "$@"; then echo "ok: $name ($((SECONDS - start))s)"; else failed+=("$name") && echo "FAILED: $name"; fi
}
formatted() {
	local files
	files=$(gofmt -l cmd internal nomad scripts images) || return 1
	[ -z "$files" ] || { echo "run gofmt -w on:"; echo "$files"; return 1; }
}
ui() { (cd ui && npm ci --ignore-scripts --no-audit --no-fund && npm run build && npm run typecheck) && touch internal/server/dist/.keep; }

step "gofmt" formatted
step "ui build and types" ui # first: the Go build embeds it
step "go build" go build ./...
step "go vet" go vet ./...
# .golangci.yml's rules (F7: VMs are deleted only through fleet.RemoveVM). golangci-lint is built
# from tools/golangci-lint, pinned with its modules in that go.sum; the rule's own test in
# internal/lintrules runs the same binary.
lintdir=$(mktemp -d)
trap 'rm -rf "$lintdir"' EXIT
lint() { CGO_ENABLED=0 go -C tools/golangci-lint build -o "$lintdir/golangci-lint" github.com/golangci/golangci-lint/v2/cmd/golangci-lint && "$lintdir/golangci-lint" run ./...; }
step "lint" lint
export GROVE_GOLANGCI_LINT="$lintdir/golangci-lint"
step "go test" go test ./...
step "previous release reads what this one saves" scripts/check-old-reads-new.sh

skipped=""
if [ -n "${TLA2TOOLS_JAR:-}" ] && command -v lake >/dev/null 2>&1 && command -v "${QUINT:-quint}" >/dev/null 2>&1; then
	step "spec" spec/check.sh
else
	skipped="; not run here: the proofs in spec/ (their tools are not installed)"
fi

if [ ${#failed[@]} -gt 0 ]; then
	printf 'check.sh: FAILED: %s\n' "$(IFS=,; echo "${failed[*]}")$skipped"
	exit 1
fi
echo "check.sh: all passed$skipped"

#!/usr/bin/env bash
# Everything a change must pass before it is merged. Argos runs this on each pull request, on its own
# Mac, and posts the result as argos/validate; GitHub's runners are not needed for it. It uses the
# network only to fetch Go and npm packages and the pinned tools below, and writes only in this
# checkout and its caches (~/.cache/grove-check holds the large tools).
#
# It runs the proofs, model checks and CodeQL queries of spec/ and Specify's gate every time: a tool
# that can't be installed fails the check, never skips it. Only GitHub's CI runs what needs a machine
# of its own (a real Nomad on ports 4646-4648, the pf firewall as root) and the linters for the
# Windows installer and the generated Homebrew formula.
#
# Needs git, curl, Go, Node and npm, uv, Java 17 or later and a C compiler.
set -uo pipefail
unset GIT_DIR GIT_WORK_TREE GIT_INDEX_FILE GIT_PREFIX GIT_COMMON_DIR
cd "$(dirname "$0")/.." || exit 1

if ! command -v go >/dev/null 2>&1; then
	for dir in "$HOME/.local/share/grove-build/go/bin" /opt/homebrew/bin /usr/local/go/bin; do
		[ -x "$dir/go" ] && PATH="$dir:$PATH" && break
	done
fi
# A Mac that runs Argos has a Java outside its PATH.
if ! java -version >/dev/null 2>&1; then
	for home in "$HOME"/.argos/jre/*/Contents/Home "$HOME"/.argos/jre/*; do
		[ -x "$home/bin/java" ] && export JAVA_HOME="$home" PATH="$home/bin:$PATH" && break
	done
fi
java -version >/dev/null 2>&1 || { echo "check.sh: Java 17 or later not found"; exit 127; }
for tool in go node npm uv curl; do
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
cache="${XDG_CACHE_HOME:-$HOME/.cache}/grove-check"
fetch() { # url sha256 file: keeps the file only when its checksum matches
	local actual
	curl --fail --silent --show-error --location --proto '=https' --retry 3 --output "$3.part" "$1" || return 1
	if command -v sha256sum >/dev/null 2>&1; then actual=$(sha256sum "$3.part"); else actual=$(shasum -a 256 "$3.part"); fi
	[ "${actual%% *}" = "$2" ] || { echo "checksum mismatch for $1, got ${actual%% *}"; rm -f "$3.part"; return 1; }
	mv -f "$3.part" "$3"
}
# The tools of spec/ and of Specify's gate: the same pins as the spec job in .github/workflows/ci.yml.
tools() {
	mkdir -p "$cache" && bash formal/install-tools.sh || return 1
	[ -x "$cache/py/bin/python" ] || uv venv --quiet "$cache/py" || return 1
	VIRTUAL_ENV="$cache/py" uv pip install --quiet ruff==0.17.2 shellcheck-py==0.11.0.1 || return 1
	if [ -z "${TLA2TOOLS_JAR:-}" ]; then
		export TLA2TOOLS_JAR="$cache/tla2tools-1.7.4.jar"
		[ -f "$TLA2TOOLS_JAR" ] || fetch https://github.com/tlaplus/tlaplus/releases/download/v1.7.4/tla2tools.jar \
			936a262061c914694dfd669a543be24573c45d5aa0ff20a8b96b23d01e050e88 "$TLA2TOOLS_JAR" || return 1
	fi
	[ -z "${CODEQL:-}" ] || return 0
	local version=2.27.3 os=linux64 sum=64518dc413c8e7b5733fee2489e830a899bb1e3f28c8873b5869d5cc90164c5c dir
	[ "$(uname -s)" = Linux ] || { os=osx64 sum=5a035e81cd8c76622d0e453d1d5197cfee46177f171d623f15fbb560a0b2b215; }
	export CODEQL="$cache/codeql-$version/codeql"
	[ ! -x "$CODEQL" ] || return 0
	dir=$(mktemp -d "$cache/.codeql.XXXXXX") || return 1
	fetch "https://github.com/github/codeql-action/releases/download/codeql-bundle-v$version/codeql-bundle-$os.tar.gz" "$sum" "$dir/codeql.tar.gz" &&
		tar -xzf "$dir/codeql.tar.gz" -C "$dir" && mv "$dir/codeql" "$cache/codeql-$version"
	local result=$?
	rm -rf "$dir"
	return $result
}
scripts_lint() { git ls-files -z '*.sh' | xargs -0 shellcheck && ruff check . && ruff format --check .; }
ui_tests() { (cd ui && npm run lint && npm test) && python3 -B spec/merge-junit.py reports/junit.xml reports/ui-junit.xml; }
gate() { lake env formal/specify gate --base "${SPECIFY_BASE:-origin/main}" --no-cache; }
ui() { (cd ui && npm ci --ignore-scripts --no-audit --no-fund && npm run build && npm run typecheck) && touch internal/server/dist/.keep; }

export PATH="$PWD/.specify/tools/bin:$cache/py/bin:$PATH"
step "pinned tools" tools
step "gofmt" formatted
step "shell and Python lint" scripts_lint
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

step "proofs, models and linked tests" spec/check.sh
step "ui lint and tests" ui_tests # joins its results to the report spec/check.sh just wrote
step "specify gate" gate

if [ ${#failed[@]} -gt 0 ]; then
	printf 'check.sh: FAILED: %s\n' "$(IFS=,; echo "${failed[*]}")"
	exit 1
fi
echo "check.sh: all passed"

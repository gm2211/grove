#!/bin/bash
# Installs Specify (gm2211/specify) and the tools its gate runs: Quint with Apalache and TLC, Lean,
# AEL, LemmaScript with Dafny, Verus with its Rust toolchain, and OpenSpec.
#
#   install.sh all | <tool>...
#
# Used by images/runner/Dockerfile, images/macos-worker/macos-worker.pkr.hcl and, at a macOS VM's
# boot, by the fleet startup script (internal/fleet/formaltools.go), which brings an older image's
# tools up to the pins of the running grove. Run it as root.
#
# Every version and SHA-256 is in pins/ and npm/package-lock.json (update.sh rewrites them). A
# download that does not match its pin installs nothing. Each version goes into a directory of its
# own, <prefix>/<tool>/<version>, and <prefix>/<tool>/current moves to it only once it is complete,
# so a failed update leaves the tool that was there. An installed version is not fetched again.
#
# macOS's own bash is 3.2: no associative arrays, no ${x,,}.
# shellcheck disable=SC2016 # the $ in single quotes are for the commands this writes
set -euo pipefail
umask 022

here=$(cd "$(dirname "$0")" && pwd)
prefix=${GROVE_FORMAL_PREFIX:-/opt/grove/formal}
bin=${GROVE_FORMAL_BIN:-/usr/local/bin}

# One tool per image layer, the ones that change least first (images/runner/Dockerfile).
all_tools="lean verus apalache dafny tla quint-evaluator ael npm specify"

case "$(uname -s)-$(uname -m)" in
Linux-x86_64) platform=linux_amd64 ;;
Linux-aarch64 | Linux-arm64) platform=linux_arm64 ;;
Darwin-arm64) platform=darwin_arm64 ;;
*) echo "formal-tools: no pins for $(uname -s) $(uname -m)" >&2; exit 2 ;;
esac

work=""
trap '[ -z "$work" ] || rm -rf "$work"' EXIT

fail() { echo "formal-tools: $*" >&2; exit 1; }

sha256() {
  if command -v sha256sum >/dev/null 2>&1; then sha256sum "$1"; else shasum -a 256 "$1"; fi | awk '{ print $1 }'
}

# pin <tool> <key>: the value of KEY=value in pins/<tool>.env, read as data and never sourced.
pin() {
  local value
  value=$(sed -n "s/^$2=//p" "$here/pins/$1.env")
  case "$value" in "" | *[!A-Za-z0-9._+-]*) fail "pins/$1.env has no usable $2" ;; esac
  printf '%s\n' "$value"
}

# fetch <url> <sha256> <file>
fetch() {
  local got
  curl -fsSL --proto '=https' --tlsv1.2 --retry 3 --connect-timeout 20 -o "$3" "$1" || fail "cannot download $1"
  got=$(sha256 "$3")
  [ "$got" = "$2" ] || fail "$1 has SHA-256 $got, the pin says $2"
}

# wrapper <name>: a command on PATH, its body from stdin. A script rather than a link: Lean and
# Verus find their own files from the path they were started by, and some tools need a variable.
wrapper() {
  local tmp
  mkdir -p "$bin"
  tmp=$(mktemp "$bin/.grove-formal.XXXXXX")
  { printf '#!/bin/sh\n# Installed by grove (images/formal-tools/install.sh).\n'; cat; } >"$tmp"
  chmod 0755 "$tmp"
  mv -f "$tmp" "$bin/$1"
}

# Homebrew's JDK is keg-only, and macOS's own /usr/bin/java only says there is none.
java_env='if [ -z "${JAVA_HOME:-}" ] && [ -d /opt/homebrew/opt/openjdk@21 ]; then
  export JAVA_HOME=/opt/homebrew/opt/openjdk@21/libexec/openjdk.jdk/Contents/Home
  export PATH="$JAVA_HOME/bin:$PATH"
fi'

version_of() {
  case "$1" in
  npm) sha256 "$here/npm/package-lock.json" ;;
  *) pin "$1" VERSION ;;
  esac
}

# Each fill_<tool> puts its files into $1, for version $2.
fill_specify() {
  fetch "https://github.com/gm2211/specify/releases/download/v$2/specify-$2.tgz" "$(pin specify SHA256)" "$work/a"
  tar -xzf "$work/a" -C "$1" --strip-components=1 --no-same-owner
  [ "$("$1/bin/specify" --version)" = "$2" ] || fail "specify does not report version $2"
}
fill_npm() {
  cp "$here/npm/package.json" "$here/npm/package-lock.json" "$1/"
  # npm checks every package against the lock file's integrity hash; no package's scripts run.
  (cd "$1" && npm ci --ignore-scripts --omit=dev --no-audit --no-fund --cache "$work/npm-cache" >/dev/null) ||
    fail "npm ci failed"
}
fill_apalache() {
  fetch "https://github.com/apalache-mc/apalache/releases/download/v$2/apalache.tgz" "$(pin apalache SHA256)" "$work/a"
  tar -xzf "$work/a" -C "$1" --no-same-owner
}
fill_quint_evaluator() {
  local triple
  case "$platform" in
  linux_amd64) triple=x86_64-unknown-linux-gnu ;;
  linux_arm64) triple=aarch64-unknown-linux-gnu ;;
  darwin_arm64) triple=aarch64-apple-darwin ;;
  esac
  fetch "https://github.com/informalsystems/quint/releases/download/evaluator%2F$2/quint_evaluator-$triple.tar.gz" \
    "$(pin quint-evaluator "SHA256_$platform")" "$work/a"
  tar -xzf "$work/a" -C "$1" --no-same-owner
  chmod 0755 "$1/quint_evaluator"
}
fill_tla() {
  fetch "https://github.com/tlaplus/tlaplus/releases/download/v$2/tla2tools.jar" "$(pin tla SHA256)" "$1/tla2tools.jar"
}
fill_lean() {
  local suffix
  case "$platform" in
  linux_amd64) suffix=linux ;;
  linux_arm64) suffix=linux_aarch64 ;;
  darwin_arm64) suffix=darwin_aarch64 ;;
  esac
  fetch "https://github.com/leanprover/lean4/releases/download/v$2/lean-$2-$suffix.tar.zst" \
    "$(pin lean "SHA256_$platform")" "$work/a"
  zstd -dcq "$work/a" | tar -xf - -C "$1" --strip-components=1 --no-same-owner
}
fill_ael() {
  local triple
  case "$platform" in
  linux_amd64) triple=x86_64-unknown-linux-gnu ;;
  linux_arm64) triple=aarch64-unknown-linux-gnu ;;
  darwin_arm64) triple=aarch64-apple-darwin ;;
  esac
  fetch "https://github.com/0xff-ai/ael/releases/download/v$2/ael-$triple.tar.gz" "$(pin ael "SHA256_$platform")" "$work/a"
  tar -xzf "$work/a" -C "$1" --no-same-owner
}
fill_dafny() {
  local asset z3
  case "$platform" in
  linux_arm64)
    # Dafny publishes no arm64 Linux archive. Its NuGet package is the same release as portable
    # .NET code (the image has the runtime), and Z3 publishes an arm64 build of the solver.
    fetch "https://api.nuget.org/v3-flatcontainer/dafny/$2/dafny.$2.nupkg" "$(pin dafny "SHA256_$platform")" "$work/a"
    unzip -q "$work/a" -d "$1/nupkg"
    z3=$(pin dafny Z3_VERSION)
    fetch "https://github.com/Z3Prover/z3/releases/download/z3-$z3/z3-$z3-arm64-glibc-2.34.zip" \
      "$(pin dafny "Z3_SHA256_$platform")" "$work/z"
    unzip -qj "$work/z" '*/bin/z3' -d "$1"
    chmod 0755 "$1/z3"
    chmod -R a+rX "$1"
    ;;
  linux_amd64 | darwin_arm64)
    asset=x64-ubuntu-22.04
    [ "$platform" = linux_amd64 ] || asset=arm64-macos-13
    fetch "https://github.com/dafny-lang/dafny/releases/download/v$2/dafny-$2-$asset.zip" "$(pin dafny "SHA256_$platform")" "$work/a"
    unzip -q "$work/a" -d "$1"
    ;;
  esac
}
fill_verus() {
  local suffix rust rustup triple
  case "$platform" in
  linux_amd64) suffix=x86-linux triple=x86_64-unknown-linux-gnu ;;
  linux_arm64) suffix=arm64-linux triple=aarch64-unknown-linux-gnu ;;
  darwin_arm64) suffix=arm64-macos triple=aarch64-apple-darwin ;;
  esac
  fetch "https://github.com/verus-lang/verus/releases/download/release/$2/verus-$2-$suffix.zip" \
    "$(pin verus "SHA256_$platform")" "$work/a"
  unzip -q "$work/a" -d "$work/verus"
  mv "$work/verus/verus-$suffix" "$1/verus"
  # Verus runs its rustc through rustup and accepts only this toolchain. It stays private to Verus:
  # a job's own Rust is never this one.
  rust=$(pin verus RUST_TOOLCHAIN)
  rustup=$(pin verus RUSTUP_VERSION)
  mkdir "$1/bin"
  fetch "https://static.rust-lang.org/rustup/archive/$rustup/$triple/rustup-init" \
    "$(pin verus "RUSTUP_SHA256_$platform")" "$1/bin/rustup"
  chmod 0755 "$1/bin/rustup"
  # rustup checks each component against the hashes in the toolchain's signed-over-TLS manifest.
  RUSTUP_HOME="$1/rustup" CARGO_HOME="$work/cargo" "$1/bin/rustup" toolchain install "$rust" \
    --profile minimal --no-self-update >/dev/null 2>&1 || fail "cannot install Rust $rust for Verus"
}

commands_for() {
  case "$1" in
  specify) printf 'exec "%s/specify/current/bin/specify" "$@"\n' "$prefix" | wrapper specify ;;
  npm)
    wrapper quint <<EOS
export QUINT_HOME="\${QUINT_HOME:-$prefix/quint-home}"
$java_env
exec "$prefix/npm/current/node_modules/.bin/quint" "\$@"
EOS
    printf 'exec "%s/npm/current/node_modules/.bin/lsc" "$@"\n' "$prefix" | wrapper lsc
    printf 'export OPENSPEC_TELEMETRY="${OPENSPEC_TELEMETRY:-0}"\nexec "%s/npm/current/node_modules/.bin/openspec" "$@"\n' "$prefix" | wrapper openspec
    ;;
  apalache)
    mkdir -p "$prefix/quint-home"
    ln -sfn "../apalache/$2" "$prefix/quint-home/apalache-dist-$2"
    ;;
  quint-evaluator)
    mkdir -p "$prefix/quint-home"
    ln -sfn "../quint-evaluator/$2" "$prefix/quint-home/rust-evaluator-$2"
    ;;
  tla)
    wrapper tlc <<EOS
$java_env
exec java -cp "\${TLA2TOOLS_JAR:-$prefix/tla/current/tla2tools.jar}" tlc2.TLC "\$@"
EOS
    ;;
  lean)
    printf 'exec "%s/lean/current/bin/lean" "$@"\n' "$prefix" | wrapper lean
    printf 'exec "%s/lean/current/bin/lake" "$@"\n' "$prefix" | wrapper lake
    ;;
  ael) printf 'exec "%s/ael/current/ael" "$@"\n' "$prefix" | wrapper ael ;;
  dafny)
    # Dafny is a .NET program, which wants ICU for locales unless told to do without.
    if [ "$platform" = linux_arm64 ]; then
      wrapper dafny <<EOS
export DOTNET_SYSTEM_GLOBALIZATION_INVARIANT=1
# Dafny looks for its solver beside itself, where the NuGet package has none, then on PATH as "z3".
export PATH="$prefix/dafny/current:\$PATH"
exec dotnet "$prefix/dafny/current/nupkg/tools/net8.0/any/Dafny.dll" "\$@"
EOS
    else
      printf 'export DOTNET_SYSTEM_GLOBALIZATION_INVARIANT=1\nexec "%s/dafny/current/dafny/dafny" "$@"\n' "$prefix" | wrapper dafny
    fi
    ;;
  verus)
    wrapper verus <<EOS
export RUSTUP_HOME="$prefix/verus/current/rustup"
export PATH="$prefix/verus/current/bin:\$PATH"
unset RUSTUP_TOOLCHAIN
exec "$prefix/verus/current/verus/verus" "\$@"
EOS
    ;;
  esac
}

install_tool() {
  local tool=$1 version dir old
  version=$(version_of "$tool")
  dir="$prefix/$tool/$version"
  if [ -f "$dir/.complete" ] && [ "$(readlink "$prefix/$tool/current" 2>/dev/null)" = "$version" ]; then
    echo "formal-tools: $tool $version is installed"
    return
  fi
  if [ ! -f "$dir/.complete" ]; then
    echo "formal-tools: installing $tool $version"
    work=$(mktemp -d "${TMPDIR:-/tmp}/grove-formal.XXXXXX")
    rm -rf "$dir"
    mkdir -p "$dir"
    "fill_$(printf '%s' "$tool" | tr - _)" "$dir" "$version"
    touch "$dir/.complete"
    rm -rf "$work"
    work=""
  fi
  ln -sfn "$version" "$prefix/$tool/current"
  commands_for "$tool" "$version"
  # The version this one replaced.
  for old in "$prefix/$tool"/*; do
    case "$old" in "$dir" | "$prefix/$tool/current") ;; *) rm -rf "$old" ;; esac
  done
  for old in "$prefix"/quint-home/*; do
    if [ -L "$old" ] && [ ! -e "$old" ]; then rm -f "$old"; fi
  done
}

[ $# -gt 0 ] || { echo "usage: install.sh all | <tool>... (tools: $all_tools)" >&2; exit 2; }
# shellcheck disable=SC2086 # one word per tool
[ "$*" != all ] || set -- $all_tools
for tool in "$@"; do
  case " $all_tools " in *" $tool "*) ;; *) fail "unknown tool $tool" ;; esac
done
for tool in "$@"; do install_tool "$tool"; done

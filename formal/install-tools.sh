#!/usr/bin/env bash
# Managed by Specify. Refresh with the new release's upgrade command.
#
# Installs the verification tools this project needs into .specify/tools/, which Specify puts on
# PATH. Every download is pinned and checksum-verified. Nothing is installed globally, and the
# script never uses sudo or a package manager.
#
#   bash formal/install-tools.sh             # tools linked in openspec/ and .ael/
#   bash formal/install-tools.sh ael quint   # named tools only
#   bash formal/install-tools.sh --check     # report missing tools, install nothing
#
# The pins match the defaults of gm2211/specify/.github/workflows/formal.yml@v0.14.1.
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
home="$root/.specify/tools"
bin="$home/bin"

quint_version=0.33.1
quint_integrity=sha512-EYsgxr9SEsumYiix6pD8jbXPiPJoNbQaUxnrLE+dSVL+B9eQHPkVjSW7CBFEoBeMhau/1n70DAQOKvgxa1pVfw==
lean_version=4.35.0
ael_version=0.3.0
verus_version=0.2026.11.02.8bf68ee
verus_rust_toolchain=1.99.1
lemmascript_version=0.6.20
lemmascript_integrity=sha512-aEY3ptjMoqslc58NqlspcuSsF0Ofln/MgadL99HpZ/oTeT+5Dsp0kAYEwy7bVwgcWk+NQXs/D5LDo9DDCSyoLw==
dafny_version=4.11.0

case "$(uname -s)-$(uname -m)" in
  Linux-x86_64) platform=linux-x64 ;;
  Linux-aarch64 | Linux-arm64) platform=linux-arm64 ;;
  Darwin-arm64) platform=macos-arm64 ;;
  Darwin-x86_64) platform=macos-x64 ;;
  *) platform=unsupported ;;
esac

# Archive name and sha256 for each tool and platform.
asset() {
  case "$1-$platform" in
    ael-linux-x64) echo "ael-x86_64-unknown-linux-gnu.tar.gz 77fb50379f891f3ae3923cd16dbd9d64b5da8dfcbc3b19fc58583ac9240c4b4c" ;;
    ael-linux-arm64) echo "ael-aarch64-unknown-linux-gnu.tar.gz 09456de5f2de2560cd496b8509034458077e1db5ab458e19edc652a643d38ecb" ;;
    ael-macos-arm64) echo "ael-aarch64-apple-darwin.tar.gz 28706e5ec4373fa09a58b8ffcd8683aee5a4ae2543779331ee842958372fa016" ;;
    ael-macos-x64) echo "ael-x86_64-apple-darwin.tar.gz 0ecb43e3bdb0d7b90b42e49e941dd3ab46d9cfb72e8fce1822fe172a442202cd" ;;
    lean-linux-x64) echo "lean-${lean_version}-linux.tar.zst 7289597a44543246c9227b8cae501767e095ce17f6d448b95fc4a8dc97268f6d" ;;
    lean-linux-arm64) echo "lean-${lean_version}-linux_aarch64.tar.zst c8f0f8a3920e839718b1343e6781fd80a3e9b1024fbcd7078eb30f54e806b028" ;;
    lean-macos-arm64) echo "lean-${lean_version}-darwin_aarch64.tar.zst c0c6f34f35ba1dcc5c4a5fd106fefab9eb5e8469712624dd2c868d51b63177c2" ;;
    lean-macos-x64) echo "lean-${lean_version}-darwin.tar.zst 0b43be5c7ecfb36016566a41005ab62bdb04743e6bfd5837e45f796ef4750b4e" ;;
    verus-linux-x64) echo "verus-${verus_version}-x86-linux.zip f3a0119292df8855e4435da8130bee1873b0e6a60c306accf81a08ea687bba3c" ;;
    verus-macos-arm64) echo "verus-${verus_version}-arm64-macos.zip 3086974d1afebf8b9f6fee2939b626486a12248c0dab528b9262ea652b863326" ;;
    verus-macos-x64) echo "verus-${verus_version}-x86-macos.zip c43dc9bac0a35a7551ffd56c838abe6145b85867b50506200631eccf221acd2e" ;;
    dafny-linux-x64) echo "dafny-${dafny_version}-x64-ubuntu-22.04.zip a46a9ff7cdd720f7955854c78e95df13f4cfe6b80691b05f8654fe19e8267179" ;;
    dafny-macos-arm64) echo "dafny-${dafny_version}-arm64-macos-13.zip c90c75e7d5db9c6ccbb7127840dfe43f0ac938b039a7ebed146d8ead383a572f" ;;
    dafny-macos-x64) echo "dafny-${dafny_version}-x64-macos-13.zip 5fc0de946c5b2fad33f16bd22a5b06f4fd0dfa7f6d770284237e3f1f3ca9f73d" ;;
    *) return 1 ;;
  esac
}

# Executables each tool provides.
commands() {
  case "$1" in
    lean) echo "lean lake" ;;
    lemmascript) echo "lsc dafny" ;;
    *) echo "$1" ;;
  esac
}

sha256() {
  if command -v sha256sum >/dev/null; then sha256sum "$1"; else shasum -a 256 "$1"; fi | cut -d' ' -f1
}

download() { # url file expected-sha256
  curl --fail --silent --show-error --location --proto '=https' --retry 3 --output "$2" "$1"
  local actual
  actual="$(sha256 "$2")"
  if [[ "$actual" != "$3" ]]; then
    echo "Checksum mismatch for ${1##*/}: expected $3, got $actual" >&2
    exit 1
  fi
}

npm_tarball() { # url file expected-integrity
  curl --fail --silent --show-error --location --proto '=https' --retry 3 --output "$2" "$1"
  local actual
  actual="sha512-$(openssl dgst -sha512 -binary "$2" | base64 | tr -d '\n')"
  if [[ "$actual" != "$3" ]]; then
    echo "Checksum mismatch for ${1##*/}: expected $3, got $actual" >&2
    exit 1
  fi
}

# The executable that ends with the given path inside an extracted archive.
found() { # dir suffix
  local path
  path="$(find "$1" -maxdepth 4 -type f -path "*/$2" -perm -u+x | sort | head -n 1)"
  [[ -n "$path" ]] || { echo "No $2 in ${1##*/}" >&2; return 1; }
  echo "$path"
}

link() { # name target
  [[ -n "$2" ]] || return 1
  mkdir -p "$bin"
  printf '#!/bin/sh\nexec "%s" "$@"\n' "$2" > "$bin/$1"
  chmod 755 "$bin/$1"
}

extract_zst() { # archive dir
  if tar --version 2>/dev/null | grep -q GNU; then
    need zstd Lean || return 1
    tar --zstd -xf "$1" -C "$2"
  else
    tar -xf "$1" -C "$2"
  fi
}

unsupported() {
  echo "$1: no pinned build for $(uname -s) $(uname -m). Install it by hand or rely on the Specify CI workflow." >&2
  return 1
}

need() { # command purpose
  command -v "$1" >/dev/null || { echo "$2 needs $1 on PATH." >&2; return 1; }
}

install_ael() {
  local spec name sum dir="$home/ael-$ael_version"
  spec="$(asset ael)" || { unsupported ael; return; }
  read -r name sum <<< "$spec"
  mkdir -p "$dir"
  download "https://github.com/0xff-ai/ael/releases/download/v${ael_version}/$name" "$work/$name" "$sum"
  tar -xzf "$work/$name" -C "$dir"
  link ael "$(found "$dir" ael)"
}

install_lean() {
  local spec name sum dir="$home/lean-$lean_version"
  spec="$(asset lean)" || { unsupported lean; return; }
  read -r name sum <<< "$spec"
  mkdir -p "$dir"
  download "https://github.com/leanprover/lean4/releases/download/v${lean_version}/$name" "$work/$name" "$sum"
  extract_zst "$work/$name" "$dir"
  link lean "$(found "$dir" bin/lean)"
  link lake "$(found "$dir" bin/lake)"
}

install_verus() {
  local spec name sum dir="$home/verus-$verus_version"
  spec="$(asset verus)" || { unsupported verus; return; }
  read -r name sum <<< "$spec"
  need unzip Verus
  mkdir -p "$dir"
  download "https://github.com/verus-lang/verus/releases/download/release/${verus_version}/$name" "$work/$name" "$sum"
  unzip -qo "$work/$name" -d "$dir"
  link verus "$(found "$dir" verus)"
  if command -v rustup >/dev/null; then
    rustup toolchain install "$verus_rust_toolchain" --profile minimal
  else
    echo "Verus also needs Rust $verus_rust_toolchain through rustup (https://rustup.rs)." >&2
  fi
}

install_quint() {
  need npm Quint
  need openssl Quint
  npm_tarball "https://registry.npmjs.org/@informalsystems/quint/-/quint-${quint_version}.tgz" \
    "$work/quint.tgz" "$quint_integrity"
  npm install --global --prefix "$home/quint-$quint_version" --no-audit --no-fund "$work/quint.tgz"
  link quint "$home/quint-$quint_version/bin/quint"
  command -v java >/dev/null ||
    echo "Quint model checking (quint verify) also needs Java 17 or later on PATH." >&2
}

install_lemmascript() {
  local spec name sum dir="$home/dafny-$dafny_version"
  need npm LemmaScript
  need openssl LemmaScript
  need unzip Dafny
  spec="$(asset dafny)" || { unsupported lemmascript; return; }
  read -r name sum <<< "$spec"
  npm_tarball "https://registry.npmjs.org/lemmascript/-/lemmascript-${lemmascript_version}.tgz" \
    "$work/lsc.tgz" "$lemmascript_integrity"
  npm install --global --prefix "$home/lemmascript-$lemmascript_version" --ignore-scripts \
    --no-audit --no-fund "$work/lsc.tgz"
  mkdir -p "$dir"
  download "https://github.com/dafny-lang/dafny/releases/download/v${dafny_version}/$name" "$work/$name" "$sum"
  unzip -qo "$work/$name" -d "$dir"
  link lsc "$home/lemmascript-$lemmascript_version/bin/lsc"
  link dafny "$(found "$dir" dafny)"
}

# Tools the project links: Formal: lines in OpenSpec and an AEL model.
required() {
  if [[ -d "$root/openspec" ]]; then
    grep -rhoE '^[[:space:]]*-[[:space:]]+Formal:[[:space:]]+(quint|lean|verus|lemmascript)\b' \
      "$root/openspec" --include='*.md' --exclude-dir=archive | awk '{print $NF}' || true
  fi
  if [[ -f "$root/.ael/kcl.mod" ]]; then echo ael; fi
}

check=false
tools=()
for arg in "$@"; do
  case "$arg" in
    --check) check=true ;;
    ael | lean | quint | verus | lemmascript) tools+=("$arg") ;;
    *) echo "Unknown argument: $arg (expected --check, ael, lean, quint, verus or lemmascript)" >&2; exit 2 ;;
  esac
done
if [[ ${#tools[@]} -eq 0 ]]; then
  while read -r tool; do [[ -n "$tool" ]] && tools+=("$tool"); done < <(required | sort -u)
fi
if [[ ${#tools[@]} -eq 0 ]]; then
  echo "No verification tools are linked in this project."
  exit 0
fi

export PATH="$bin:$PATH"
missing=()
for tool in "${tools[@]}"; do
  for cmd in $(commands "$tool"); do
    if ! command -v "$cmd" >/dev/null; then missing+=("$tool"); break; fi
  done
done
if [[ ${#missing[@]} -eq 0 ]]; then
  echo "Installed: ${tools[*]}"
  exit 0
fi
if [[ "$check" == true ]]; then
  echo "Missing: ${missing[*]}. Run bash formal/install-tools.sh ${missing[*]}"
  exit 1
fi

mkdir -p "$home"
printf '*\n' > "$home/.gitignore"
work="$(mktemp -d "$home/.download.XXXXXX")"
trap 'rm -rf "$work"' EXIT
failed=()
for tool in "${missing[@]}"; do
  echo "Installing $tool into .specify/tools" >&2
  "install_$tool" || failed+=("$tool")
done
for tool in "${missing[@]}"; do
  for cmd in $(commands "$tool"); do
    if command -v "$cmd" >/dev/null; then
      if [[ "$cmd" == lsc ]]; then flag=version; else flag=--version; fi
      echo "$cmd: $("$cmd" "$flag" 2>&1 | head -n 1)"
    elif [[ " ${failed[*]} " != *" $tool "* ]]; then
      failed+=("$tool")
    fi
  done
done
if [[ ${#failed[@]} -gt 0 ]]; then
  echo "Not installed: ${failed[*]}. The Specify CI workflow installs the same pinned tools." >&2
  exit 1
fi

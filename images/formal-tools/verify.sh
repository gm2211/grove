#!/bin/bash
# Runs every tool install.sh put on PATH on a small real problem, as whoever calls it: the image
# builds run it as an unprivileged user with an empty home, which is how a job finds the tools. A
# missing library, solver or runtime shows here and not in someone's gate.
set -euo pipefail

prefix=${GROVE_FORMAL_PREFIX:-/opt/grove/formal}
export PATH="${GROVE_FORMAL_BIN:-/usr/local/bin}:$PATH"
dir=$(mktemp -d "${TMPDIR:-/tmp}/grove-formal-verify.XXXXXX")
trap 'rm -rf "$dir"' EXIT
export HOME="$dir/home"
mkdir "$HOME"
cd "$dir"

# expect <what> <text the output must hold> <command>...
expect() {
  local what=$1 text=$2 out
  shift 2
  if out=$("$@" 2>&1) && grep -qF -- "$text" <<<"$out"; then
    echo "ok: $what"
  else
    echo "$out" >&2
    echo "formal-tools: $what does not work" >&2
    exit 1
  fi
}

# Specify's own example: TLC, Apalache, the simulator and a Lean proof, through its gate's runner.
cp -R "$prefix/specify/current/examples/counter" counter
expect "specify with Quint (TLC, Apalache, simulation) and Lean" "incrementPreservesNonnegative" \
  specify formal check --root counter --timeout-ms 300000 --format text

cat >m.qnt <<'EOS'
module m {
  var x: int
  action init = x' = 0
  action step = x' = 1 - x
  val inv = x >= 0
}
EOS
expect "quint run (its Rust evaluator)" "[ok]" quint run m.qnt --main=m --invariant=inv --max-samples=10 --backend=rust

cat >T.tla <<'EOS'
---- MODULE T ----
EXTENDS Integers
VARIABLE x
Init == x = 0
Next == x' = 1 - x
====
EOS
printf 'INIT Init\nNEXT Next\n' >T.cfg
expect "tlc" "No error has been found" tlc T.tla

expect "lake" "Lean version" lake --version

cat >d.dfy <<'EOS'
lemma Square(x: int) ensures x * x >= 0 {}
EOS
expect "dafny" "0 errors" dafny verify d.dfy

cat >p.ts <<'EOS'
export function clamp(x: number): number {
  //@ ensures \result >= 0
  if (x < 0) return 0;
  return x;
}
EOS
expect "lsc" "" lsc check --backend=dafny p.ts

cat >v.rs <<'EOS'
use vstd::prelude::*;
verus! {
pub fn clamp(x: i32) -> (r: i32) ensures r >= 0 { if x < 0 { 0 } else { x } }
}
EOS
expect "verus" "1 verified, 0 errors" verus --crate-type=lib v.rs

expect "ael" "" ael --version
expect "openspec" "" openspec --version
echo "formal-tools: every tool works"

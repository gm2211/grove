import Grove

/-! `grove-spec`: the Lean transcriptions as a filter, for internal/conformance's differential
tests. Each input line is `<command> <args...>` (tab-separated); each output line is the answer.

  uid-action <expectedUID> <currentUID> <exec|delete> → "ok" or "refused"
  output <log|artifact|diagnostic> <payload> → "refused"
  scope <METHOD> <path>     → the scope requiredScope demands (Scope.encode)
  artifact <path>           → "ok" or "refused" (safeArtifactPath)
  admit <kind> <7 bits>     → production validateBuildPolicy
  vm <label> <8 bits> [block rules...] → fleet.IsolatedVM
  pf <enabled> <hook> [rules...] / iptables <forward> <user> [rules...] → guest readiness
-/

open Grove

def methodOf : String → Auth.Method
  | "GET" => .GET | "POST" => .POST | "PUT" => .PUT | "DELETE" => .DELETE | _ => .other

def kindOf : String → Option Offline.Kind
  | "build" => some .build
  | "agent" => some .agent
  | "shell" => some .shell
  | _ => none

def bit : String → Option Bool
  | "0" => some false
  | "1" => some true
  | _ => none

def offlineQuery : List String → Option Bool
  | "pf" :: e :: h :: rules => do
    return Firewall.macReady (← bit e) (← bit h) rules
  | "iptables" :: f :: u :: rules => do
    return Firewall.linuxReady (← bit f) (← bit u) rules
  | ["admit", k, p, i, g, q, c, s, r] => do
    return Offline.admit ⟨← kindOf k, ← bit p, ← bit i, ← bit g, ← bit q, ← bit c, ← bit s, ← bit r⟩
  | "vm" :: l :: h :: c :: a :: n :: d :: b :: w :: s :: rules => do
    return Offline.isolatedVM ⟨l, ← bit h, ← bit c, ← bit a, ← bit n, ← bit d, ← bit b,
                                ← bit w, ← bit s, rules⟩
  | _ => none

def channelOf : String → Option JobOutput.Channel
  | "log" => some .log | "artifact" => some .artifact
  | "diagnostic" => some .diagnostic | _ => none

def answer (line : String) : String :=
  match line.splitOn "\t" with
  | ["scope", m, p] => String.ofList (Auth.requiredScope (methodOf m) p.toList).encode
  | ["artifact", p] => if ArtifactPath.safe p.toList then "ok" else "refused"
  | ["uid-action", expected, current, op] =>
    if op != "exec" && op != "delete" then "error"
    else if UIDAction.allowed expected current then "ok" else "refused"
  | ["output", channel, _payload] => match channelOf channel with
    | none => "error"
    | some c => if JobOutput.allowed c then "ok" else "refused"
  | fields => match offlineQuery fields with
    | some true => "ok"
    | some false => "refused"
    | none => "error"

partial def loop (stdin : IO.FS.Stream) (stdout : IO.FS.Stream) : IO Unit := do
  let line ← stdin.getLine
  if line.isEmpty then return
  stdout.putStrLn (answer (String.ofList (line.toList.filter (· != (Char.ofNat 10)))))
  loop stdin stdout

def main : IO Unit := do
  loop (← IO.getStdin) (← IO.getStdout)

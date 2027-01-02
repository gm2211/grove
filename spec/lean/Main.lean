import Grove

/-! `grove-spec`: the Lean transcriptions as a filter, for internal/conformance's differential
tests. Each input line is `<command> <args...>` (tab-separated); each output line is the answer.

  scope <METHOD> <path>     → the scope requiredScope demands (Scope.encode)
  artifact <path>           → "ok" or "refused" (safeArtifactPath)
  padmit <17 bits>          → the refusal code PrivateJob.admit gives: four pool bits (exists,
                              offline, macOS, modelKnown), then the request's thirteen in
                              privatejob.Request's field order, each "0" or "1"
  pkeep <maxLine> <line>    → "keep" or "drop" (PrivateJob.keepLine)
-/

open Grove

def methodOf : String → Auth.Method
  | "GET" => .GET | "POST" => .POST | "PUT" => .PUT | "DELETE" => .DELETE | _ => .other

def bit (c : Char) : Bool := c == '1'

def padmit (bits : List Char) : String :=
  match bits.map bit with
  | [e, o, m, k, a, b, c, d, f, g, h, i, j, l, t, u, v] =>
    (PrivateJob.admit ⟨a, b, c, d, f, g, h, i, j, l, t, u, v⟩ ⟨e, o, m, k⟩).code
  | _ => "error"

def answer (line : String) : String :=
  match line.splitOn "\t" with
  | ["scope", m, p] => String.ofList (Auth.requiredScope (methodOf m) p.toList).encode
  | ["artifact", p] => if ArtifactPath.safe p.toList then "ok" else "refused"
  | ["padmit", bits] => padmit bits.toList
  | ["pkeep", n, l] => match n.toNat? with
    | some m => if PrivateJob.keepLine m l.toList then "keep" else "drop"
    | none => "error"
  | _ => "error"

partial def loop (stdin : IO.FS.Stream) (stdout : IO.FS.Stream) : IO Unit := do
  let line ← stdin.getLine
  if line.isEmpty then return
  stdout.putStrLn (answer (String.ofList (line.toList.filter (· != (Char.ofNat 10)))))
  loop stdin stdout

def main : IO Unit := do
  loop (← IO.getStdin) (← IO.getStdout)

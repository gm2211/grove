import Std

/-! S31: unconditional output quarantine. Logs, artifacts and diagnostics are
job-controlled bytes, including legacy records. There is no debug/enable branch.
This proves byte noninterference at the modeled output boundary, not absence of
all covert channels: status, timing and resource use remain outside the claim.
Integration must route every output sink through this boundary. -/
namespace Grove.JobOutput

inductive Channel where
  | log | artifact | diagnostic
  deriving DecidableEq, Repr

structure Attempt where
  channel : Channel
  payload : String
  deriving DecidableEq, Repr

/-- The production policy refuses collection and serving for every channel. -/
def allowed (_channel : Channel) : Bool := false

/-- An observation contains no payload, even if historical bytes already exist. -/
def expose (channel : Channel) (payload : String) : Option String :=
  if allowed channel then some payload else none

theorem S31_sealed (channel : Channel) (payload : String) :
    expose channel payload = none := by rfl

/-- Includes nonempty attempted writes and reads of historical payloads. -/
def observe (attempts : List Attempt) : List (Option String) :=
  attempts.map fun a => expose a.channel a.payload

/-- Any sequence of payloads produces only refusal observations. -/
theorem sealed_history (attempts : List Attempt) :
    observe attempts = List.replicate attempts.length none := by
  induction attempts with
  | nil => rfl
  | cons a as ih => simpa only [observe, List.map_cons, expose, allowed, Bool.false_eq_true, ↓reduceIte, List.length_cons, List.replicate_succ] using congrArg (none :: ·) ih

/-- Arbitrarily changing every byte and channel cannot affect the observable
result, provided the public number of requests is unchanged. -/
theorem S31_noninterference (left right : List Attempt)
    (publicShape : left.length = right.length) : observe left = observe right := by
  rw [sealed_history, sealed_history, publicShape]

/-- Negative control: returning unmasked job bytes leaks a fresh value even when
the original credential is absent. No actual credentials occur in this model. -/
def legacyExpose (payload : String) : Option String := some payload

theorem legacy_counterexample :
    legacyExpose "synthetic-derived-a" ≠ legacyExpose "synthetic-derived-b" ∧
    expose .log "synthetic-derived-a" = expose .log "synthetic-derived-b" ∧
    expose .artifact "synthetic-nonempty" = none := by decide

end Grove.JobOutput

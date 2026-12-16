import Std

/-! S30: a name can be rebound between any two operations. Compare and action are
one atomic transition at the authority owning the VM; a client-side read is not
that transition. UID uniqueness and this server-side atomicity are assumptions.
The model includes exec, delete and arbitrary name replacement. -/
namespace Grove.UIDAction

inductive Operation where
  | exec | delete
  deriving DecidableEq, Repr

def allowed (expected current : String) : Bool :=
  !expected.isEmpty && !current.isEmpty && expected == current

inductive Event where
  | replace (uid : String)
  | act (expected : String) (operation : Operation)
  deriving DecidableEq, Repr

/-- The observation records the requested and actually affected immutable UIDs.
An empty current UID means no resource is bound to the name. -/
def step (current : String) : Event → String × Option (String × String)
  | .replace uid => (uid, none)
  | .act expected op =>
    if allowed expected current then
      (match op with | .exec => current | .delete => "", some (expected, current))
    else (current, none)

theorem allowed_exact (expected current : String) :
    allowed expected current = true ↔
      expected.isEmpty = false ∧ current.isEmpty = false ∧ expected = current := by
  simp [allowed, Bool.and_eq_true, and_assoc]

/-- Every successful exec or delete affects exactly the nonempty requested UID. -/
theorem S30_action_bound (current : String) (event : Event) (expected actual : String)
    (h : (step current event).2 = some (expected, actual)) :
    expected = actual ∧ actual.isEmpty = false := by
  cases event with
  | replace uid => simp [step] at h
  | act requested op =>
    simp only [step] at h
    split at h
    · rename_i guard
      have eqs := (allowed_exact requested current).mp guard
      simp only [Option.some.injEq, Prod.mk.injEq] at h
      rcases h with ⟨rfl, rfl⟩
      exact ⟨eqs.2.2, eqs.2.1⟩
    · simp at h

/-- Replacing a name after a stale read cannot redirect either operation. -/
theorem S30_stale_refused (expected replacement : String) (op : Operation)
    (different : expected ≠ replacement) :
    step replacement (.act expected op) = (replacement, none) := by
  simp [step, allowed, different]

def observe (current : String) : List Event → List (String × String)
  | [] => []
  | e :: es => (step current e).2.toList ++ observe (step current e).1 es

/-- Quantifies over arbitrary replacement/exec/delete interleavings. -/
theorem S30_history_bound (current : String) (events : List Event)
    (expected actual : String) (h : (expected, actual) ∈ observe current events) :
    expected = actual ∧ actual.isEmpty = false := by
  induction events generalizing current with
  | nil => simp [observe] at h
  | cons e es ih =>
    simp only [observe, List.mem_append, Option.mem_toList] at h
    rcases h with h | h
    · exact S30_action_bound current e expected actual h
    · exact ih _ h

/-- Non-vacuity: both operations work for a matching nonempty identity. -/
theorem matching_nonvacuity :
    step "uid-a" (.act "uid-a" .exec) = ("uid-a", some ("uid-a", "uid-a")) ∧
    step "uid-a" (.act "uid-a" .delete) = ("", some ("uid-a", "uid-a")) := by decide

/-- Negative control: reading the UID and later operating by name hits a replacement. -/
def legacyAction (checked current : String) : Option (String × String) :=
  if checked.isEmpty then none else some (checked, current)

theorem read_then_act_counterexample :
    legacyAction "uid-a" "uid-b" = some ("uid-a", "uid-b") := by decide

end Grove.UIDAction

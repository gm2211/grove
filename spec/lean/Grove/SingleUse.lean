import Std

/-!
# S27: single-use immutable VM identities

A per-UID projection of an arbitrary interleaving of runner operations. `claim` is an
atomic compare-and-set of a persistent controller marker. `start` checks the exact
UID/runner/operation binding and atomically creates the guest marker before accepting
execution. The same runner retrying the same operation is included. Neither marker
is removed on cancellation, crash, retirement or retry; retirement is terminal.

These are explicit storage/identity assumptions encoded in the transition relation,
not claims about filesystem atomicity or the deployed implementation. A history is
any finite serialization of these atomic transitions; scheduling and crashes between
transitions are unrestricted. A start here means authorization to enter a build, not
proof that a shell actually executes. Crashes may consume a VM without doing work.
-/
namespace Grove.SingleUse

abbrev UID := Nat
abbrev Runner := Nat
abbrev Operation := Nat

structure Binding where
  runner : Runner
  operation : Operation
  deriving DecidableEq, Repr

structure State where
  controller : Option Binding := none
  guest : Bool := false
  retired : Bool := false
  deriving DecidableEq, Repr

inductive Action where
  | claim (binding : Binding)
  | start (binding : Binding)
  | cancel
  | crash
  | retire
  | retry
  deriving DecidableEq, Repr

structure Event where
  uid : UID
  action : Action
  deriving DecidableEq, Repr

/-- The result's second component records an accepted start, independently of any
history or start counter. Events addressed to another immutable UID cannot affect it. -/
def step (uid : UID) (s : State) (e : Event) : State × Bool :=
  if e.uid ≠ uid then (s, false) else
  match e.action with
  | .claim b =>
    if s.controller = none ∧ s.retired = false then
      ({ s with controller := some b }, false)
    else (s, false)
  | .start b =>
    if s.controller = some b ∧ s.guest = false ∧ s.retired = false then
      ({ s with guest := true }, true)
    else (s, false)
  | .cancel | .retire => ({ s with retired := true }, false)
  | .crash | .retry => (s, false)

/-- A successful controller claim survives every lifecycle event and rival claim. -/
theorem controller_persistent (uid : UID) (s : State) (e : Event) (b : Binding)
    (h : s.controller = some b) : (step uid s e).1.controller = some b := by
  unfold step
  split
  · exact h
  · cases e.action <;> simp only
    · simp [h]
    · split <;> exact h
    · exact h
    · exact h
    · exact h
    · exact h

/-- An accepted start is addressed to this UID and bound to its recorded claimant
and operation; a different operation from the same runner is also refused. -/
theorem accepted_authorized (uid : UID) (s : State) (e : Event)
    (h : (step uid s e).2 = true) :
    e.uid = uid ∧ ∃ b, e.action = .start b ∧ s.controller = some b ∧
      s.guest = false ∧ s.retired = false := by
  unfold step at h
  split at h
  · cases h
  · rename_i huid
    refine ⟨by simpa using huid, ?_⟩
    cases ha : e.action <;> simp only [ha] at h
    · split at h <;> cases h
    · rename_i b
      split at h
      · rename_i guard
        exact ⟨b, rfl, guard⟩
      · cases h
    · cases h
    · cases h
    · cases h
    · cases h

/-- Small executable observer for differential tests: final durable state and number
of accepted starts for a UID. No duplicate filtering is performed by this observer. -/
def observe (uid : UID) (s : State) : List Event → State × Nat
  | [] => (s, 0)
  | e :: es =>
    let (next, accepted) := step uid s e
    let (last, count) := observe uid next es
    (last, (if accepted then 1 else 0) + count)

def budget (s : State) : Nat := if s.guest then 0 else 1

/-- Creating the durable guest marker consumes the sole available start. -/
theorem step_budget (uid : UID) (s : State) (e : Event) :
    (if (step uid s e).2 then 1 else 0) + budget (step uid s e).1 ≤ budget s := by
  unfold step
  split
  · simp
  · cases e.action <;> simp only
    · split <;> simp [budget]
    · split
      · rename_i h
        simp [budget, h.2.1]
      · simp
    · simp [budget]
    · simp
    · simp [budget]
    · simp

/-- The accounting bound holds for every finite history and arbitrary initial state. -/
theorem history_budget (uid : UID) (s : State) (events : List Event) :
    (observe uid s events).2 + budget (observe uid s events).1 ≤ budget s := by
  induction events generalizing s with
  | nil => simp [observe]
  | cons e es ih =>
    have localBound := step_budget uid s e
    have tailBound := ih (step uid s e).1
    simp only [observe] at *
    omega

/-- S27: at most one accepted start for each immutable UID over any finite history,
including competing runners and arbitrarily many lifecycle events and retries. -/
theorem S27_at_most_one (uid : UID) (events : List Event) :
    (observe uid {} events).2 ≤ 1 := by
  have h := history_budget uid {} events
  simp only [budget, Bool.false_eq_true, ↓reduceIte] at h
  omega

/-- Non-vacuity: two different UIDs can each accept one start, while a competing runner,
a same-operation retry, and post-crash starts on the first UID are refused. -/
def exampleHistory : List Event :=
  [⟨7, .claim ⟨1, 10⟩⟩, ⟨7, .claim ⟨2, 20⟩⟩,
   ⟨7, .start ⟨2, 20⟩⟩, ⟨7, .start ⟨1, 10⟩⟩,
   ⟨7, .retry⟩, ⟨7, .start ⟨1, 10⟩⟩, ⟨7, .crash⟩,
   ⟨7, .start ⟨1, 10⟩⟩, ⟨7, .cancel⟩, ⟨7, .retire⟩,
   ⟨8, .claim ⟨2, 20⟩⟩, ⟨8, .start ⟨2, 20⟩⟩]

theorem independent_nonvacuity :
    (observe 7 {} exampleHistory).2 = 1 ∧
    (observe 8 {} exampleHistory).2 = 1 := by decide

/-- Negative control: an implementation that forgets the guest marker after a crash
permits a second start even though the controller claim remains bound. -/
def forgetfulStep (uid : UID) (s : State) (e : Event) : State × Bool :=
  if e.uid = uid ∧ e.action = .crash then ({ s with guest := false }, false)
  else step uid s e

def forgetfulCount (uid : UID) (s : State) : List Event → Nat
  | [] => 0
  | e :: es =>
    let (next, accepted) := forgetfulStep uid s e
    (if accepted then 1 else 0) + forgetfulCount uid next es

theorem lost_marker_counterexample :
    forgetfulCount 7 {} [⟨7, .claim ⟨1, 10⟩⟩, ⟨7, .start ⟨1, 10⟩⟩,
      ⟨7, .crash⟩, ⟨7, .start ⟨1, 10⟩⟩] = 2 := by decide

end Grove.SingleUse

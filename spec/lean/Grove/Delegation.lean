import Grove.Broker

/-!
# S28. Authority delegated through job broker entries

S8 proves properties of where the original credential goes. Here a provider may
return fresh credentials and change arbitrary state. Even perfect removal of the
original credential cannot undo these effects.

Only requests using a broker entry are represented. Anonymous connections, a
caller's own secrets, clone authorization, logs, artifacts and requests already
accepted before a refresh are outside this model. The trace starts at a lookup
boundary and assumes a single production control plane after upgrade.
-/
namespace Grove.Delegation
open Grove.Broker

structure Call where
  now : Nat
  placeholder : Str
  host : Str
  source : Addr
  operation : Nat

/-- A successful fetch replaces the cache. Failed or skipped fetches preserve it.
Ignoring expiry sweeps is conservative for the empty-store invariant. -/
inductive Event where
  | refresh (success : Bool) (candidates : List Entry)
  | request (call : Call)

/-- Model the early return of dispatch.BrokerEntries. In the legacy case the
candidates represent entries already selected for this worker and address. -/
def publish (offline : Bool) (candidates : List Entry) : List Entry :=
  if offline then [] else candidates

/-- Provider state can include persistent permissions, charges or externally
visible data. Outputs are abstract values rather than HTTP encodings. -/
abbrev Provider (σ : Type) := σ → Entry → Call → σ × List Str

/-- Give masking its strongest interpretation for the original value. -/
def invoke {σ : Type} (provider : Provider σ) (cache : List Entry) (world : σ) (c : Call) :
    σ × List Str :=
  match lookup cache c.now c.placeholder c.host c.source with
  | .error _ => (world, [])
  | .ok e =>
    let (next, values) := provider world e c
    (next, values.filter (· != e.token))

def run {σ : Type} (provider : Provider σ) (offline : Bool) (cache : List Entry) (world : σ) :
    List Event → σ × List Str
  | [] => (world, [])
  | .refresh success candidates :: rest =>
    run provider offline (if success then publish offline candidates else cache) world rest
  | .request c :: rest =>
    let (next, reply) := invoke provider cache world c
    let (last, later) := run provider offline cache next rest
    (last, reply ++ later)

/-- An arbitrary provider cannot change state or send *any* reply through
broker entries from an empty cache, even with arbitrary refresh failures. -/
theorem empty_cache {σ : Type} (provider : Provider σ) (world : σ) (events : List Event) :
    run provider true [] world events = (world, []) := by
  induction events with
  | nil => rfl
  | cons e rest ih =>
    cases e with
    | refresh ok candidates => cases ok <;> simpa [run, publish] using ih
    | request c => simp [run, invoke, lookup, ih]

/-- S28. One completed replacement from the offline dispatcher is enough to
establish the invariant for every later lookup, even from an arbitrary cache. -/
theorem S28_after_sync {σ : Type} (provider : Provider σ) (world : σ)
    (old candidates : List Entry) (events : List Event) :
    run provider true old world (.refresh true candidates :: events) = (world, []) := by
  exact empty_cache provider world events

private def oldEntry : Entry :=
  ⟨"placeholder".toList, .github, "original".toList, 2, some 7⟩

private def call : Call := ⟨1, oldEntry.placeholder, "github.com".toList, 7, 0⟩

/-- Abstract issuer, independent of any real service or API. -/
private def issue : Provider Nat := fun n e _ => (n + 1, [e.token, "fresh".toList])

/-- Negative controls. A valid binding and removal of the original value still
allow a new value and an external change. A failed first sync preserves that
authority until expiry. A successful offline sync removes it. -/
theorem S28_masking_is_insufficient :
    run issue false [] 0 [.refresh true [oldEntry], .request call] = (1, ["fresh".toList]) ∧
    run issue true [oldEntry] 0 [.refresh false [], .request call] = (1, ["fresh".toList]) ∧
    run issue true [oldEntry] 0 [.refresh true [oldEntry], .request call] = (0, []) := by
  decide

end Grove.Delegation

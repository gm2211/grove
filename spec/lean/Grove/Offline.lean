import Std

/-!
# S26. Offline admission and observed VM configuration

These functions model two separate checkpoints. The earlier validation of the
kind, repository URL parsing, actual guest readiness and the decision to invoke
both checkpoints are outside these functions. See the differential tests in
internal/dispatch and internal/fleet. In particular, a Softnet rule is data here.
-/
namespace Grove.Offline

inductive Kind | build | agent | shell
  deriving DecidableEq, Repr

structure Request where
  kind : Kind
  knownPool : Bool
  isolated : Bool
  poolGPU : Bool
  requestGPU : Bool
  credentials : Bool
  namedSecrets : Bool
  canonicalRepo : Bool
  deriving Repr

/-- Production validateBuildPolicy with the legacy fixture option disabled. -/
def admit (r : Request) : Bool :=
  if !r.knownPool || !r.isolated || r.poolGPU then false
  else if r.requestGPU || r.credentials || r.namedSecrets then false
  else match r.kind with
    | .shell => true
    | .build | .agent => r.canonicalRepo

/-- State the obligations separately from the order of the Go guards. -/
def Authorized (r : Request) : Prop :=
  r.knownPool = true ∧ r.isolated = true ∧ r.poolGPU = false ∧
  r.requestGPU = false ∧ r.credentials = false ∧ r.namedSecrets = false ∧
  (r.kind ≠ .shell → r.canonicalRepo = true)

/-- Both directions matter. A blanket rejection would violate this theorem. -/
theorem S26_admission (r : Request) : admit r = true ↔ Authorized r := by
  cases r with
  | mk k _ _ _ _ _ _ _ =>
    cases k <;> simp [Authorized, admit, and_assoc]

/-- Project list lengths and optional strings to presence exactly where IsolatedVM
does. Preserve the entire ordered block list and the offline version string. -/
structure VM where
  label : String
  headless : Bool
  noClipboard : Bool
  noAudio : Bool
  nested : Bool
  hostDirs : Bool
  bridge : Bool
  allow : Bool
  softnet : Bool
  block : List String
  deriving DecidableEq, Repr

def isolatedVM (v : VM) : Bool :=
  v.label == "v1" && v.headless && v.noClipboard && v.noAudio && !v.nested &&
  !v.hostDirs && !v.bridge && !v.allow && v.softnet &&
  v.block == ["out @host", "out 0.0.0.0/0"]

def required : VM where
  label := "v1"
  headless := true
  noClipboard := true
  noAudio := true
  nested := false
  hostDirs := false
  bridge := false
  allow := false
  softnet := true
  block := ["out @host", "out 0.0.0.0/0"]

/-- Exactly one accepted projection, including for arbitrary strings and lists. -/
theorem S26_vm (v : VM) : isolatedVM v = true ↔ v = required := by
  cases v
  simp [isolatedVM, required, and_assoc]

structure Attempt where
  request : Request
  observed : VM

/-- A scheduler may offer an arbitrary sequence of candidates, including retries
and fallback pools. Additional checks can remove candidates from the result. -/
def eligible (offers : List Attempt) : List Attempt :=
  offers.filter fun a => admit a.request && isolatedVM a.observed

theorem S26_every_attempt (offers : List Attempt) (a : Attempt) :
    a ∈ eligible offers ↔ a ∈ offers ∧ Authorized a.request ∧ a.observed = required := by
  simp [eligible, S26_admission, S26_vm]

theorem admits_offline_build :
    admit ⟨.build, true, true, false, false, false, false, true⟩ = true ∧
    isolatedVM required = true := by decide

end Grove.Offline

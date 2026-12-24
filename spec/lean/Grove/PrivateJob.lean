import Grove.Str

/-!
# Private jobs leave nothing readable and send nothing out (S26, S27 in spec/README.md)

A private job runs a program (a local model server) on words only its caller may read, in an
offline VM of its own. docs/PRIVATE-JOBS.md has the design; internal/privatejob the code.

Three parts:

1. `admit` transcribes `privatejob.Admit` (internal/privatejob/admit.go), check for check, and
   `keepLine` transcribes `privatejob.KeepOutput`. internal/conformance compares both with the Go
   functions on every input of `admit` and on generated and hostile lines for `keepLine`.
2. A model of where a private job's bytes go (`writes`) and what is left once it is over
   (`afterEnd`), for every behaviour of the program in the VM and of the fleet (`World`), with
   the rules grove follows as switches (`Rules`).
3. Theorems: under grove's rules (`main`), whatever the program does, nothing leaves the VM's
   network (`noEgress`), plaintext and the key are only ever in memory, and once the job is over no
   place holds the plaintext or the key, so every stored copy is ciphertext under a key that no
   longer exists (`traceless`). One negative control per rule: with that rule off, some world
   breaks `safe`, so no rule is decorative.

What this does not cover (docs/PRIVATE-JOBS.md "What the proof assumes" has the full list):
- That the Go code follows each rule. `admit` and `keepLine` are compared with the Go code;
  `keyInMemory`, `takeOnce`, `keyExpires`, `freshVM` and `ramOnly` are held by Go tests
  (internal/privatejob, internal/dispatch, internal/sandbox) and CodeQL, not by this file.
- That XChaCha20-Poly1305 is sound: a ciphertext without its key tells nothing but its padded size.
- That nobody has root on the operator's Macs, that Softnet blocks what its rules say, and that
  macOS encrypts swap (the guest's and the worker Mac's) with a key it keeps in memory.
- Where the caller (Argos) sends the words, and that it seals them and forgets the key: Argos's own
  model, argos.spec/models/privateSpace.qnt.
- Sizes and times: grove sees when a job ran, for how long, and each message's size to 4 KiB.
-/

namespace Grove.PrivateJob

open Grove

/-! ## 1. Transcriptions of the Go decisions -/

/-- `privatejob.Pool` -/
structure Pool where
  exists_ : Bool
  offline : Bool
  macOS : Bool
  modelKnown : Bool
  deriving DecidableEq, Repr

/-- `privatejob.Request` -/
structure Request where
  script : Bool
  repo : Bool
  env : Bool
  meta_ : Bool
  secrets : Bool
  credentials : Bool
  environment : Bool
  xcode : Bool
  gpu : Bool
  retryLost : Bool
  ticketOK : Bool
  keyOK : Bool
  inputOK : Bool
  deriving DecidableEq, Repr

/-- `privatejob.Refusal`, spelled as `Refusal.Code` spells it. -/
inductive Refusal
  | ok | noPool | notOffline | notFreshVM | unknownModel | callerScript | hasRepo | hasEnv
  | hasMeta | hasSecrets | hasCredentials | hasEnvironment | hasXcode | hasGPU | rerun
  | badTicket | badKey | badInput
  deriving DecidableEq, Repr

def Refusal.code : Refusal → String
  | .ok => "ok" | .noPool => "noPool" | .notOffline => "notOffline"
  | .notFreshVM => "notFreshVM" | .unknownModel => "unknownModel"
  | .callerScript => "callerScript" | .hasRepo => "hasRepo" | .hasEnv => "hasEnv"
  | .hasMeta => "hasMeta" | .hasSecrets => "hasSecrets" | .hasCredentials => "hasCredentials"
  | .hasEnvironment => "hasEnvironment" | .hasXcode => "hasXcode" | .hasGPU => "hasGPU"
  | .rerun => "rerun" | .badTicket => "badTicket" | .badKey => "badKey"
  | .badInput => "badInput"

/-- `privatejob.Admit` -/
def admit (r : Request) (p : Pool) : Refusal :=
  if !p.exists_ then .noPool
  else if !p.offline then .notOffline
  else if !p.macOS then .notFreshVM
  else if !p.modelKnown then .unknownModel
  else if r.script then .callerScript
  else if r.repo then .hasRepo
  else if r.env then .hasEnv
  else if r.meta_ then .hasMeta
  else if r.secrets then .hasSecrets
  else if r.credentials then .hasCredentials
  else if r.environment then .hasEnvironment
  else if r.xcode then .hasXcode
  else if r.gpu then .hasGPU
  else if r.retryLost then .rerun
  else if !r.ticketOK then .badTicket
  else if !r.keyOK then .badKey
  else if !r.inputOK then .badInput
  else .ok

/-- What an admitted job is: offline, in a VM of its own, and carrying no field grove keeps in
the clear. These are the facts the model below takes as `Rules.offline`, `Rules.freshVM` and
(with the caller sealing its words) `Rules.sealedInput`. -/
theorem admit_ok_iff (r : Request) (p : Pool) :
    admit r p = .ok ↔
      (p.exists_ ∧ p.offline ∧ p.macOS ∧ p.modelKnown) ∧
      (!r.script ∧ !r.repo ∧ !r.env ∧ !r.meta_ ∧ !r.secrets ∧ !r.credentials ∧
        !r.environment ∧ !r.xcode ∧ !r.gpu ∧ !r.retryLost) ∧
      (r.ticketOK ∧ r.keyOK ∧ r.inputOK) := by
  rcases p with ⟨e, o, m, k⟩
  rcases r with ⟨a, b, c, d, f, g, h, i, j, l, t, u, v⟩
  all_goals cases e <;> simp [admit]
  all_goals cases o <;> simp
  all_goals cases m <;> simp
  all_goals cases k <;> simp
  all_goals cases a <;> simp
  all_goals cases b <;> simp
  all_goals cases c <;> simp
  all_goals cases d <;> simp
  all_goals cases f <;> simp
  all_goals cases g <;> simp
  all_goals cases h <;> simp
  all_goals cases i <;> simp
  all_goals cases j <;> simp
  all_goals cases l <;> simp
  all_goals cases t <;> simp
  all_goals cases u <;> simp
  all_goals cases v <;> simp

/-- `privatejob.FramePrefix` -/
def framePrefix : Str := "gpj1:".toList

def base64url (c : Char) : Bool :=
  ('A' ≤ c ∧ c ≤ 'Z') || ('a' ≤ c ∧ c ≤ 'z') || ('0' ≤ c ∧ c ≤ '9') || c == '-' || c == '_'

/-- `privatejob.KeepOutput`, with the line's length bound (`MaxLine`) as a parameter: the Go
constant is checked against the Go formula there, and the differential test passes the Go value.
Go compares bytes; the Lean side sees the line as characters, so a line with a non-ASCII
character is refused by both (it is not base64url). -/
def keepLine (maxLine : Nat) (l : Str) : Bool :=
  decide (framePrefix.length < l.length) && decide (l.length ≤ maxLine) &&
    (l.take framePrefix.length == framePrefix) && (l.drop framePrefix.length).all base64url

/-- A kept line is a frame line: the prefix, then base64url only. So whatever the program in the
VM prints, what the runner keeps carries nothing but ciphertext (and its length). -/
theorem kept_is_frame (maxLine : Nat) (l : Str) (h : keepLine maxLine l = true) :
    l.take framePrefix.length = framePrefix ∧
      ∀ c ∈ l.drop framePrefix.length, base64url c = true := by
  simp only [keepLine, Bool.and_eq_true, decide_eq_true_eq, beq_iff_eq, List.all_eq_true] at h
  exact ⟨h.1.2, h.2⟩

/-! ## 2. Where a private job's bytes go -/

/-- What a stored or sent byte is: the caller's words or the model's answer in the clear, the
job's key, ciphertext under it, or grove's own bookkeeping (ids, pool, times, sizes, status). -/
inductive Datum | plain | key | sealed | book
  deriving DecidableEq, Repr

/-- Every place a private job's bytes can be. -/
inductive Place
  /-- the caller (Argos); its own model covers it -/
  | caller
  /-- `privatejob.Keys`, in grove serve's memory -/
  | serveMem
  /-- the job's `grove sandbox run` process -/
  | runnerMem
  /-- the VM's memory -/
  | guestMem
  /-- the VM's disk: a file of the worker Mac's user, until Orchard deletes the VM -/
  | guestDisk
  /-- Nomad's state on the control plane's disk: the dispatch payload and meta -/
  | nomadState
  /-- the job record (jobs.json) and every API answer about the job -/
  | jobRecord
  /-- Nomad's allocation logs, which the API serves -/
  | logs
  /-- anywhere the VM's network reaches -/
  | net
  deriving DecidableEq, Repr

/-- What the program in the VM and the fleet may do. Every combination is a world. -/
structure World where
  /-- the program prints what it reads, or its answer, to stdout or stderr -/
  prints : Bool
  /-- it writes them to files (caches, logs) -/
  writes : Bool
  /-- it tries to send them over the network -/
  sends : Bool
  /-- the VM is lost under the job (its Mac sleeps, drops off), so its disk stays until the Mac
  is back and Orchard deletes it -/
  vmLost : Bool
  /-- the job never reaches a VM (canceled, refused at dispatch, no capacity) -/
  neverStarts : Bool
  deriving DecidableEq, Repr

/-- The rules. `main` has them all; each control turns one off. -/
structure Rules where
  /-- the dispatch payload holds the input as one frame, and the request no field grove keeps in
  the clear (`admit_ok_iff`, and the caller seals) -/
  sealedInput : Bool
  /-- the key goes from the submit body to `Keys` to the runner to the guest helper's stdin, never
  into the payload, meta or the record -/
  keyInMemory : Bool
  /-- `Keys.Take` forgets the key it hands over -/
  takeOnce : Bool
  /-- `Keys` forgets a key nobody took, after `DefaultKeyTTL` -/
  keyExpires : Bool
  /-- the program's stdout and stderr are a pipe into the guest helper, which drops them: what
  the guest's own stdout file (in its control directory) gets is only the helper's frames -/
  helperOwnsOutput : Bool
  /-- the runner keeps only frame lines of the guest's output (`keepLine`): a second layer under
  `helperOwnsOutput`, for Nomad's logs -/
  filterOut : Bool
  /-- the pool is `network: offline` -/
  offline : Bool
  /-- the VM runs this one job and is deleted after it -/
  freshVM : Bool
  /-- in the guest, the job's processes may write only to a RAM disk (a sandbox profile), so a
  file the program writes is memory, not the VM's disk -/
  ramOnly : Bool
  deriving DecidableEq, Repr

def main : Rules := ⟨true, true, true, true, true, true, true, true, true⟩

/-- Every (place, datum) a private job writes while it runs, in world `w` under rules `r`. -/
def writes (r : Rules) (w : World) : List (Place × Datum) :=
  -- The caller holds its words and the key (Argos's model is about where they go from there).
  [(.caller, .plain), (.caller, .key)] ++
  -- Submit: the payload and the record.
  [(.nomadState, .book), (.jobRecord, .book),
    (.nomadState, if r.sealedInput then .sealed else .plain)] ++
  (if r.sealedInput then [] else [(.jobRecord, .plain)]) ++
  -- The key: in grove serve's memory, or (rule off) in the payload too.
  [(.serveMem, .key)] ++
  (if r.keyInMemory then [] else [(.nomadState, .key), (.jobRecord, .key)]) ++
  (if w.neverStarts then [] else
    -- The runner takes the key and pushes it to the guest helper; the helper opens the input.
    [(.runnerMem, .key), (.guestMem, .key), (.guestMem, .plain), (.guestMem, .sealed)] ++
    -- The helper's sealed answer: the guest's control directory, the runner, the logs.
    [(.guestDisk, .sealed), (.runnerMem, .sealed), (.logs, .sealed), (.guestDisk, .book)] ++
    (if w.prints then
      if r.helperOwnsOutput then [(.guestMem, .plain)]
      -- Else the guest's stdout file, in its control directory, which the runner follows.
      else [(.guestDisk, .plain), (.runnerMem, .plain)] ++
        (if r.filterOut then [] else [(.logs, .plain)])
     else []) ++
    (if w.writes then [(if r.ramOnly then .guestMem else .guestDisk, .plain)] else []) ++
    (if w.sends && !r.offline then [(.net, .plain)] else []))

/-- What survives once the job is over and `Keys` has expired what nobody took. -/
def survives (r : Rules) (w : World) : Place → Bool
  | .caller => false         -- the caller's own model (Argos drops the key after reading)
  | .serveMem => if w.neverStarts then !r.keyExpires else !r.takeOnce
  | .runnerMem => false      -- the runner's process has exited
  | .guestMem => false       -- the helper has exited, the VM is off or gone
  | .guestDisk => !w.neverStarts && (!r.freshVM || w.vmLost)
  | .nomadState | .jobRecord | .logs | .net => true

def afterEnd (r : Rules) (w : World) : List (Place × Datum) :=
  (writes r w).filter (fun pd => survives r w pd.1)

/-! ## 3. The properties -/

/-- Nothing reaches the network. -/
def noEgress (r : Rules) (w : World) : Bool := (writes r w).all (fun pd => pd.1 != .net)

/-- While the job runs, the plaintext is only in the caller and the VM's memory, and the key only
in memory: the caller, `Keys`, the runner and the VM. -/
def inMemoryOnly (r : Rules) (w : World) : Bool :=
  (writes r w).all fun
    | (p, .plain) => p == .caller || p == .guestMem
    | (p, .key) => p == .caller || p == .serveMem || p == .runnerMem || p == .guestMem
    | _ => true

/-- Once it is over, no place holds the plaintext or the key: every stored copy is ciphertext
under a key that exists nowhere, or bookkeeping. -/
def traceless (r : Rules) (w : World) : Bool :=
  (afterEnd r w).all (fun pd => pd.2 != .plain && pd.2 != .key)

def safe (r : Rules) (w : World) : Bool := noEgress r w && inMemoryOnly r w && traceless r w

def world (a b c d e : Bool) : World := ⟨a, b, c, d, e⟩

/-- S26 and S27: under grove's rules, every world is safe. -/
theorem main_safe : ∀ a b c d e : Bool, safe main (world a b c d e) = true := by decide

/-- A sanity check: the model has jobs that run and answer, so `main_safe` is about real jobs. -/
theorem main_answers : (writes main (world false false false false false)).contains
    (.logs, .sealed) = true := by decide

/-! ### Negative controls: each rule is needed -/

/-- The caller's words in the payload or a clear field are stored on the control plane's disk. -/
theorem control_sealedInput :
    safe { main with sealedInput := false } (world false false false false false) = false := by
  decide

/-- A key in the payload is stored next to the ciphertext it opens. -/
theorem control_keyInMemory :
    safe { main with keyInMemory := false } (world false false false false false) = false := by
  decide

/-- A key `Keys` keeps after handing it over outlives the job. -/
theorem control_takeOnce :
    safe { main with takeOnce := false } (world false false false false false) = false := by
  decide

/-- A key nobody took stays in `Keys` for good. -/
theorem control_keyExpires :
    safe { main with keyExpires := false } (world false false false false true) = false := by
  decide

/-- A program whose output goes straight to the guest's stdout file leaves what it prints on the
VM's disk, which a lost VM keeps until its Mac is back. -/
theorem control_helperOwnsOutput :
    safe { main with helperOwnsOutput := false } (world true false false true false) = false := by
  decide

/-- The runner's filter is the second layer for Nomad's logs: with the helper's pipe gone, it alone
keeps them clear in every world. -/
theorem filter_alone_keeps_logs_clear : ∀ a b c d e : Bool,
    (writes { main with helperOwnsOutput := false } (world a b c d e)).all
      (fun pd => pd != (.logs, .plain)) = true := by decide

/-- Without either layer, what the program prints is in Nomad's logs. -/
theorem control_filterOut :
    safe { main with helperOwnsOutput := false, filterOut := false }
      (world true false false false false) = false := by
  decide

/-- A program that phones home reaches the internet. -/
theorem control_offline :
    safe { main with offline := false } (world false false true false false) = false := by
  decide

/-- A VM that is kept after the job keeps what the program left on its disk: with files on the
VM's disk instead of the RAM disk, a reused VM holds them for the next job's owner to read. -/
theorem control_freshVM :
    safe { main with freshVM := false, ramOnly := false } (world false true false false false)
      = false := by
  decide

/-- A program that writes a cache leaves it on the VM's disk, which a lost VM keeps until its Mac
is back. -/
theorem control_ramOnly :
    safe { main with ramOnly := false } (world false true false true false) = false := by
  decide

end Grove.PrivateJob

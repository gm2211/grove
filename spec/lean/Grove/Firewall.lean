import Std

/-!
# S29. Guest firewall decisions after normalization

Model the policy accepted by readyOutput in internal/sandbox/backend.go.
Inputs are normalized rules, not raw pfctl or iptables text. The semantics here
are deliberately narrow: new packets reaching the checked chain or anchor.
State-table bypasses, other anchors, translation, interface selection and
continued kernel enforcement are separate deployment obligations.
-/
namespace Grove.Firewall

/-- "both" is one combined TCP/UDP rule. Unexpected rules must fail admission. -/
def expand (rule : String) : List String :=
  if rule == "both" then ["tcp", "udp"] else [rule]

def macReady (enabled hook : Bool) (rules : List String) : Bool :=
  let atoms := rules.flatMap expand
  enabled && hook && decide atoms.Nodup && atoms.all (["tcp", "udp", "off"].contains ·) &&
    atoms.contains "tcp" && atoms.contains "udp" && atoms.contains "off"

inductive Transport | tcp | udp | other
  deriving DecidableEq, Repr

structure Packet where
  loopback : Bool
  jobUser : Bool
  transport : Transport
  deriving Repr

/-- Every accepted rule is a quick block, so a matching block decides the packet. -/
def macBlocks (rules : List String) (p : Packet) : Bool :=
  (rules.flatMap expand).any fun r =>
    (r == "off" && !p.loopback) ||
    (p.jobUser && ((r == "tcp" && p.transport == .tcp) ||
                   (r == "udp" && p.transport == .udp)))

/-- Covers either IP family, irrespective of the destination address. -/
theorem S29_mac (enabled hook : Bool) (rules : List String)
    (ready : macReady enabled hook rules = true) (p : Packet)
    (scope : p.loopback = false ∨ (p.jobUser = true ∧ p.transport ≠ .other)) :
    macBlocks rules p = true := by
  simp only [macReady, Bool.and_eq_true, List.contains_iff_mem] at ready
  obtain ⟨⟨⟨_, tcp⟩, udp⟩, off⟩ := ready
  apply List.any_eq_true.mpr
  rcases scope with h | ⟨user, proto⟩
  · exact ⟨"off", off, by simp [h]⟩
  · cases ht : p.transport with
    | tcp => exact ⟨"tcp", tcp, by simp [user]⟩
    | udp => exact ⟨"udp", udp, by simp [user]⟩
    | other => exact (proto ht).elim

/-- The two hook flags mean the first FORWARD and DOCKER-USER rules jump
to the expected next chain. Unknown suffixes after the final DROP are inert. -/
def linuxReady (forward user : Bool) (rules : List String) : Bool :=
  forward && user && rules.take 4 == ["related", "docker", "bridge", "drop"]

inductive Output | docker | bridge | other
  deriving DecidableEq

/-- First matching rule wins. A return, an unknown rule or a fallthrough
provides no guarantee of a denial. -/
def linuxBlocks (establishedOrRelated : Bool) (out : Output) : List String → Bool
  | [] => false
  | rule :: rest =>
    if rule == "related" then !establishedOrRelated && linuxBlocks establishedOrRelated out rest
    else if rule == "docker" then out == .docker || linuxBlocks establishedOrRelated out rest
    else if rule == "bridge" then out == .bridge || linuxBlocks establishedOrRelated out rest
    else rule == "drop"

/-- This chain is IPv4 forwarding only. Linux also relies on Docker network none. -/
theorem S29_linux (forward user : Bool) (rules : List String)
    (ready : linuxReady forward user rules = true) (out : Output) :
    linuxBlocks false out rules = true := by
  simp only [linuxReady, Bool.and_eq_true, beq_iff_eq] at ready
  have eq := List.take_append_drop 4 rules
  rw [ready.2] at eq
  rw [← eq]
  cases out <;> simp [linuxBlocks]

/-- Positive examples and scope limits. The guard permits management traffic
outside the job account on loopback and returns established traffic. -/
theorem firewall_controls :
    macReady true true ["off", "both"] = true ∧
    macBlocks ["off", "both"] ⟨true, false, .tcp⟩ = false ∧
    macBlocks ["both"] ⟨false, false, .other⟩ = false ∧
    macReady true true ["both"] = false ∧
    linuxReady true true ["related", "docker", "bridge", "drop"] = true ∧
    linuxBlocks true .other ["related", "docker", "bridge", "drop"] = false ∧
    linuxBlocks false .other ["related", "docker", "bridge"] = false ∧
    linuxReady true true ["related", "docker", "bridge"] = false := by decide

end Grove.Firewall

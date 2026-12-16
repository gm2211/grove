# Nomad node identity

## Purpose

Only nodes grove created may join Nomad. Enrol pushes a VM its pool's certificate and
introduction token only when the VM is exactly what the reconciler would have made, on a worker
the pool's selector matches; the roll call drains every node no VM accounts for.

## Requirements

### Requirement: S3 pool-identity-stays-in-pool

Grove SHALL ensure that no Nomad identity for a pool reaches a worker outside that pool.

#### Scenario: Wrong worker

- **WHEN** a VM matches a pool by name but its worker fails the selector
- **THEN** enrolment withholds the pool identity

S3. Attacker W. Security review C1 and H9. Failed before v0.1.28: a worker could create a VM of
another pool on itself and be enrolled into it. Holds assuming A3. Go test
TestEnrol_OnlyVMsTheReconcilerWouldHaveMade.

- Formal: quint spec/quint/enrol.qnt noForeignIdentity invariant main=identityFixed
- Formal: quint spec/quint/enrol.qnt noAttackerInProd invariant main=identityFixed
- Formal: quint spec/quint/enrol.qnt noForeignIdentity invariant main=identityBefore expect=fails
- Formal: quint spec/quint/enrol.qnt noAttackerInProd invariant main=identityBefore expect=fails
- Formal: quint spec/quint/enrol.qnt noAttackerInGPUPool invariant main=identityFixed
- Formal: quint spec/quint/enrol.qnt noAttackerInGPUPool invariant main=identityBefore expect=fails
- Formal: quint spec/quint/enrol.qnt noForeignIdentity main=identityFixed mode=simulate max-steps=20 samples=2000 seed=1
- Formal: quint spec/quint/enrol.qnt noAttackerInProd main=identityFixed mode=simulate max-steps=20 samples=2000 seed=1
- Implementation: internal/fleet/enrol.go
- Test-source: internal/fleet/nodetls_test.go
- Verify: test TestEnrol_OnlyVMsTheReconcilerWouldHaveMade

### Requirement: S4 roll-call-leaves-only-real-vms

Grove SHALL ensure that, after every roll call, each eligible Nomad node is a VM in Orchard,
alone, in its own pool.

#### Scenario: Wrong node pool

- **WHEN** roll call finds a node outside its assigned pool
- **THEN** Grove drains it

S4. Attackers T, W, C. Security review C1.

- Formal: quint spec/quint/enrol.qnt rollCallLeavesOnlyAccounted invariant main=identityFixed
- Formal: quint spec/quint/enrol.qnt rollCallLeavesOnlyAccounted invariant main=identityBefore
- Formal: quint spec/quint/enrol.qnt rollCallLeavesOnlyAccounted main=identityFixed mode=simulate max-steps=20 samples=2000 seed=1
- Implementation: internal/fleet/rollcall.go
- Test-source: internal/fleet/rollcall_test.go
- Verify: test TestRollCall_TakesOutNodesGroveDidNotMake
- Verify: test TestRollCall_ANodeOutsideItsNodePoolIsTakenOut

### Requirement: L8 certs-renewed-in-time

Grove SHALL ensure that a running VM's Nomad certificate is renewed before it expires.

#### Scenario: Renewal window

- **WHEN** a certificate reaches half its lifetime under normal operation
- **THEN** Grove renews it without issuing a new introduction token

L8. Holds through any outage under 11 hours; the 11-hour instance fails.

- Formal: quint spec/quint/enrol.qnt neverExpires invariant main=certsTolerant
- Formal: quint spec/quint/enrol.qnt neverExpires invariant main=certsTooManyFailures expect=fails
- Formal: quint spec/quint/enrol.qnt neverExpires main=certsTolerant mode=simulate max-steps=20 samples=2000 seed=1
- Implementation: internal/fleet/enrol.go
- Test-source: internal/fleet/nodetls_test.go
- Verify: test TestEnrol_RenewsTheCertificateHalfwayWithoutAToken

### Requirement: L9 new-vms-join

Grove SHALL ensure that a genuine new VM eventually joins Nomad, even when a previous VM of its
name still has a draining node.

#### Scenario: Stale node

- **WHEN** a restarted VM has a disconnected predecessor of the same name
- **THEN** the VM receives a fresh introduction token

L9. Temporal property (joins in enrol.qnt) under strong fairness, checked by TLC.

- Formal: quint spec/quint/enrol.qnt joins temporal main=joinFixed
- Formal: quint spec/quint/enrol.qnt joins temporal main=joinBefore expect=fails
- Implementation: internal/fleet/enrol.go
- Test-source: internal/fleet/nodetls_test.go
- Verify: test TestEnrol_ARestartedVMGetsATokenWhileItsOldNodeLingersDisconnected

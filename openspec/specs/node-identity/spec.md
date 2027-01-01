# node-identity Specification

## Purpose

Only nodes grove created may join Nomad. Enrol pushes a VM its pool's certificate and introduction
token only when the VM is exactly what the reconciler would have made, on a worker the pool's
selector matches. The roll call drains every node no VM accounts for.

## Requirements

### Requirement: S3 A pool's identity stays in its pool

No Nomad identity for a pool SHALL reach a worker outside that pool, including a GPU pool. This
holds assuming a worker's Orchard credential cannot exec into VMs on other Macs (A3).

- Invariant: yes
- Formal: quint spec/quint/enrol.qnt noForeignIdentity main=identityFixed
- Formal: quint spec/quint/enrol.qnt noForeignIdentity main=identityBefore expect=fails
- Formal: quint spec/quint/enrol.qnt noAttackerInProd main=identityFixed
- Formal: quint spec/quint/enrol.qnt noAttackerInProd main=identityBefore expect=fails
- Formal: quint spec/quint/enrol.qnt noAttackerInGPUPool main=identityFixed
- Formal: quint spec/quint/enrol.qnt noAttackerInGPUPool main=identityBefore expect=fails
- Verify: test TestEnrol_OnlyVMsTheReconcilerWouldHaveMade
- Implementation: internal/fleet/enrol.go
- Implementation: internal/fleet/gpunode.go
- Test-source: internal/fleet/nodetls_test.go

#### Scenario: A worker creates another pool's VM on itself

- **WHEN** a worker outside a pool creates a VM with that pool's exact spec
- **THEN** Enrol refuses it and pushes no certificate or token

### Requirement: S4 The roll call leaves only real VMs

After every roll call, each eligible Nomad node SHALL be a VM in Orchard, alone, in its own pool.

- Invariant: yes
- Formal: quint spec/quint/enrol.qnt rollCallLeavesOnlyAccounted main=identityFixed
- Formal: quint spec/quint/enrol.qnt rollCallLeavesOnlyAccounted main=identityBefore
- Formal: quint spec/quint/enrol.qnt rollCallLeavesOnlyAccounted main=identityLaxRollCall expect=fails
- Verify: test TestRollCall_TakesOutNodesGroveDidNotMake
- Verify: test TestRollCall_ANodeOutsideItsNodePoolIsTakenOut
- Implementation: internal/fleet/rollcall.go
- Test-source: internal/fleet/rollcall_test.go

#### Scenario: A node no VM accounts for

- **WHEN** a live Nomad node has no Orchard VM of its name
- **THEN** the roll call drains it

### Requirement: L8 Certificates are renewed in time

A running VM's Nomad certificate SHALL be renewed before it expires, through any outage under 11
hours.

- Invariant: yes
- Formal: quint spec/quint/enrol.qnt neverExpires main=certsTolerant
- Formal: quint spec/quint/enrol.qnt neverExpires main=certsTooManyFailures expect=fails
- Verify: test TestEnrol_RenewsTheCertificateHalfwayWithoutAToken
- Implementation: internal/fleet/enrol.go
- Implementation: internal/pki/pki.go
- Test-source: internal/fleet/nodetls_test.go

#### Scenario: Halfway through the lifetime

- **WHEN** a VM's 24-hour certificate is 12 hours old
- **THEN** Enrol pushes a new certificate and no introduction token

### Requirement: L9 New VMs join

A genuine new or restarted VM SHALL eventually join Nomad, even when a node of its name lingers,
eligible but disconnected, or draining.

- Formal: quint spec/quint/enrol.qnt joins temporal main=joinFixed
- Formal: quint spec/quint/enrol.qnt joins temporal main=joinBefore expect=fails
- Verify: test TestEnrol_ARestartedVMGetsATokenWhileItsOldNodeLingersDisconnected
- Verify: test TestEnrol_ABrandNewVMGetsATokenWhileANodeOfItsNameLingersDisconnected
- Implementation: internal/fleet/enrol.go
- Implementation: internal/fleet/nodes.go
- Test-source: internal/fleet/nodetls_test.go

#### Scenario: A restarted VM beside its old node

- **WHEN** a VM restarts while its previous node is still listed, disconnected
- **THEN** Enrol gives it a fresh introduction token

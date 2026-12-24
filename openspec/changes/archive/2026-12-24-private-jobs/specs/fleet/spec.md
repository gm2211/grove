## MODIFIED Requirements

### Requirement: L7 A VM is drained before it is recycled

A VM reaching its TTL SHALL be drained before Orchard recycles it, so no job lands on a dying VM,
and the pool SHALL get a replacement. This holds while DrainNode fails on fewer than four ticks in a
row.

- Formal: quint spec/quint/fleet.qnt noJobOnRecyclingVM main=fleetTTL
- Formal: quint spec/quint/fleet.qnt noJobOnRecyclingVM main=fleetTTLDrainDown expect=fails
- Formal: quint spec/quint/fleet.qnt drainedBeforeRecycle main=fleetTTL
- Formal: quint spec/quint/fleet.qnt drainedBeforeRecycle main=fleetTTLDrainDown expect=fails
- Formal: quint spec/quint/fleet.qnt alwaysComesBack temporal main=fleetTTL
- Verify: test TestRollCall_DrainsAVMAheadOfItsTTL
- Implementation: internal/fleet/rollcall.go
- Test-source: internal/fleet/rollcall_test.go

#### Scenario: Drain fails four ticks in a row

- **WHEN** DrainNode fails on four consecutive ticks before the TTL
- **THEN** the model shows a job on a recycling VM, so three is the tolerated bound

### Requirement: L10 A broken VM is rebuilt

A failed or boot-looping VM, or a not-joined VM its worker asked to rebuild, SHALL be rebuilt, once
and only while idle.

- Formal: quint spec/quint/fleet.qnt unhealthyIsRebuilt temporal main=fleetTTL
- Formal: quint spec/quint/fleet.qnt unhealthyIsRebuilt temporal main=fleetNoRebuild expect=fails
- Verify: test TestPlan_BootLoopingVM_Rebuilt
- Verify: test TestPlan_FailedVM_RebuiltAfterRetryWait
- Verify: test TestPlan_RebuildsANotJoinedVMItsWorkerAskedAboutOnce
- Implementation: internal/fleet/reconcile.go
- Implementation: internal/fleet/rejoin.go
- Test-source: internal/fleet/reconcile_test.go
- Test-source: internal/fleet/rejoin_test.go

#### Scenario: A boot-looping VM

- **WHEN** a VM keeps restarting
- **THEN** the next Plan deletes and recreates it

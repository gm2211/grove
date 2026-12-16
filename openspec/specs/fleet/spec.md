# Keeping the fleet healthy

## Purpose

The reconciler keeps Orchard's VMs matching fleet.yaml, drains a VM before its TTL recycles it,
and rebuilds VMs that fail.

## Requirements

### Requirement: L6 reconcile-converges

Grove SHALL ensure that one Plan and Apply converges from any fleet. The next Plan is empty and
stays empty, and every VM left runs on an online, unpaused worker its pool's selector matches
and that can get the pool's image.

#### Scenario: Stable fleet

- **WHEN** a plan is applied successfully and inputs remain fixed
- **THEN** the next plan has no work

L6. Go property test over 500 random fleets (TestL6_ReconcilerConvergesWithoutFlapping).

- Formal: none (Go checks convergence on 500 generated fleets)
- Implementation: internal/fleet/reconcile.go
- Test-source: internal/fleet/convergence_test.go
- Verify: test TestL6_ReconcilerConvergesWithoutFlapping

### Requirement: L7 drained-before-recycle

Grove SHALL ensure that a VM reaching its TTL is drained before Orchard recycles it, so no job
lands on a dying VM, and the pool gets a replacement.

#### Scenario: VM nears expiry

- **WHEN** a VM approaches its TTL and draining succeeds within the retry bound
- **THEN** the node drains before recycling

L7. Holds while DrainNode fails on fewer than 4 ticks in a row; the 4-failure instance fails, so
the bound is tight. "Gets a replacement" is temporal (alwaysComesBack), checked by TLC.

- Formal: quint spec/quint/fleet.qnt noJobOnRecyclingVM invariant main=fleetTTL
- Formal: quint spec/quint/fleet.qnt drainedBeforeRecycle invariant main=fleetTTL
- Formal: quint spec/quint/fleet.qnt alwaysComesBack temporal main=fleetTTL
- Formal: quint spec/quint/fleet.qnt noJobOnRecyclingVM invariant main=fleetTTLDrainDown expect=fails
- Formal: quint spec/quint/fleet.qnt noJobOnRecyclingVM main=fleetTTL mode=simulate max-steps=20 samples=2000 seed=1
- Formal: quint spec/quint/fleet.qnt drainedBeforeRecycle main=fleetTTL mode=simulate max-steps=20 samples=2000 seed=1
- Implementation: internal/fleet/rollcall.go
- Test-source: internal/fleet/rollcall_test.go
- Verify: test TestRollCall_DrainsAVMAheadOfItsTTL

### Requirement: L10 broken-vm-rebuilt

Grove SHALL rebuild a failed or boot-looping VM. When a worker requests a rebuild for
an unjoined VM, Grove rebuilds it once, only while idle and outside sealed pools.

#### Scenario: Boot loop

- **WHEN** a VM repeatedly fails to boot
- **THEN** the reconciler schedules a replacement

L10. Temporal property (unhealthyIsRebuilt in fleet.qnt), checked by TLC.

- Formal: quint spec/quint/fleet.qnt unhealthyIsRebuilt temporal main=fleetTTL
- Implementation: internal/fleet/reconcile.go
- Test-source: internal/fleet/reconcile_test.go
- Test-source: internal/fleet/rejoin_test.go
- Verify: test TestPlan_BootLoopingVM_Rebuilt
- Verify: test TestPlan_RebuildsANotJoinedVMItsWorkerAskedAboutOnce

### Requirement: S25 worker-probe-is-bounded

Grove SHALL ensure that a worker probe runs only the fixed control-plane job on one eligible
node of that worker. Grove purges the job and never redispatches it. Only one probe may run per
worker. Answered request IDs cannot run again.

#### Scenario: Repeated request

- **WHEN** a worker repeats an answered probe ID
- **THEN** no new probe starts

S25. The cooldown is ten minutes after success and thirty seconds after failure. The worker
supplies no job parameters.

- Formal: none (Go tests exercise node selection, purge and request limits)
- Implementation: internal/nomadprobe/prober.go
- Test-source: internal/nomadprobe/prober_test.go
- Verify: test TestRun_NeverTouchesAnotherWorkersVMsOrSealedGPUOrStoppedOnes
- Verify: test TestRequest_DedupesRateLimitsAndOneRunPerWorker
- Verify: test TestRun_OneVMPassesAndTheJobIsPurged

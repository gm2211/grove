# private-jobs Specification

## Purpose

A private job runs a program (a local model server) on words only its caller may read, in an
offline VM of its own, and leaves nothing readable behind. Everything grove keeps or sends is
ciphertext under a key that lives only in memory and dies with the job (docs/PRIVATE-JOBS.md).

## Requirements

### Requirement: S26 A private job leaves no trace and sends nothing out

Under grove's rules, whatever the program in the VM does and whether or not the VM is lost, a
private job SHALL send nothing over the VM's network, SHALL hold its plaintext and key only in
memory while it runs, and once it is over no place SHALL hold its plaintext or its key.

- Formal: lean spec/lean/Grove/PrivateJob.lean Grove.PrivateJob.main_safe
- Verify: test TestS26_AdmitIsTheLeanAdmit
- Verify: test TestAdmitTakesOnlyAPrivateJobInAnOfflineFreshVM
- Verify: test TestKeysGiveEachKeyOutOnceAndForgetIt
- Verify: test TestKeysExpireWhatNobodyTook
- Verify: test TestKeysRefuseBadInputAndBoundMemory
- Verify: test TestDropForgetsWithoutHandingOver
- Implementation: internal/privatejob/privatejob.go
- Implementation: internal/privatejob/admit.go
- Implementation: internal/privatejob/keys.go
- Test-source: internal/conformance/privatejob_test.go
- Test-source: internal/privatejob/privatejob_test.go

#### Scenario: A private job asks for env

- **WHEN** a private job is submitted with env, which grove would keep in the clear
- **THEN** it is refused with hasEnv

#### Scenario: A key is taken twice

- **WHEN** the runner takes a private job's key and anything asks for it again
- **THEN** the second ask gets nothing, and the key is no longer in memory

### Requirement: S27 Only sealed frames leave a private job's VM

The runner SHALL keep only frame lines (gpj1: then base64url) of a private job's output, so what
the program prints by itself never reaches Nomad's logs.

- Formal: lean spec/lean/Grove/PrivateJob.lean Grove.PrivateJob.kept_is_frame
- Verify: test TestS27_KeepOutputIsTheLeanKeepLine
- Verify: test TestKeepOutputDropsWhatAModelServerPrints
- Verify: test TestSealOpenRoundTrip
- Verify: test TestFrameHidesTheWordsAndTheirExactSize
- Verify: test TestOpenRefusesAnyOtherJobDirectionPositionOrKey
- Implementation: internal/privatejob/privatejob.go
- Test-source: internal/conformance/privatejob_test.go
- Test-source: internal/privatejob/privatejob_test.go

#### Scenario: A model server prints the account number

- **WHEN** the program in the VM prints a line that is not a frame
- **THEN** the runner drops it

### Requirement: F6 An offline pool reaches no address

A pool with network: offline SHALL run its VMs on Softnet with the host and every IPv4 address
blocked for connections the guest opens, and a macOS guest's job user SHALL reach only its
loopback; a VM of an isolated pool SHALL count as drift in an offline pool.

- Formal: none (a fixed block list and pf rule, checked by the fleet tests; that Softnet enforces them is assumption P3 in docs/PRIVATE-JOBS.md)
- Verify: test TestPlan_OfflinePool_BlocksEveryAddress
- Verify: test TestSpecDrifted_IsolatedVMInAnOfflinePool
- Verify: test TestSpecValidate_Network
- Implementation: internal/fleet/isolation.go
- Implementation: internal/fleet/load.go
- Test-source: internal/fleet/isolation_test.go

#### Scenario: A model server phones home

- **WHEN** a program in an offline VM opens a connection to any address but the guest's loopback
- **THEN** Softnet refuses it outside the guest, and pf refuses it inside

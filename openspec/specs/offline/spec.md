# offline Specification

## Purpose

Assume arbitrary dependency code executes with the job's privileges. These properties concern
admission, single use, broker authority, guest rules and job output. They do not certify a live
worker; see docs/OFFLINE.md for the acceptance procedure.

## Requirements

### Requirement: S26 Offline admission

Every eligible offline attempt SHALL require a known isolated pool, no GPU, no broker credentials or
named secrets, and exactly the approved VM configuration.

- Formal: lean spec/lean/Grove/Offline.lean Grove.Offline.S26_every_attempt
- Verify: test TestSpec_OfflineAdmission
- Verify: test TestSpec_OfflineVM
- Implementation: internal/dispatch/service.go
- Implementation: internal/dispatch/fallback.go
- Implementation: internal/fleet/isolation.go
- Test-source: internal/dispatch/spec_offline_test.go
- Test-source: internal/fleet/spec_offline_test.go

#### Scenario: A request with a named secret

- **WHEN** an offline build names a secret
- **THEN** admission refuses it

### Requirement: S27 Offline VMs are single use

Each immutable VM identity SHALL authorize at most one start across arbitrary finite interleavings
of claims, starts, retries and crashes.

- Formal: lean spec/lean/Grove/SingleUse.lean Grove.SingleUse.S27_at_most_one
- Formal: lean spec/lean/Grove/SingleUse.lean Grove.SingleUse.accepted_authorized
- Formal: lean spec/lean/Grove/SingleUse.lean Grove.SingleUse.controller_persistent
- Formal: lean spec/lean/Grove/SingleUse.lean Grove.SingleUse.lost_marker_counterexample
- Verify: test TestClaimAtomicAndPersistent
- Verify: test TestSlotsClaimSurvivesReleaseAndRestart
- Implementation: internal/sandbox/backend.go
- Implementation: internal/sandbox/slots.go
- Test-source: internal/sandbox/backend_test.go

#### Scenario: Two controllers claim one VM

- **WHEN** two processes claim the same VM UID at once
- **THEN** exactly one claim succeeds and it survives a restart

### Requirement: S28 No delegation after offline dispatch

After successful replacement from the offline dispatcher, subsequent job broker lookups SHALL NOT
change provider state or deliver provider responses.

- Formal: lean spec/lean/Grove/Delegation.lean Grove.Delegation.S28_after_sync
- Formal: lean spec/lean/Grove/Delegation.lean Grove.Delegation.S28_masking_is_insufficient
- Verify: test TestSpec_OfflineBrokerUpgrade
- Implementation: internal/dispatch/credentials.go
- Implementation: internal/broker/registry.go
- Test-source: internal/dispatch/spec_offline_test.go

#### Scenario: A lookup after the empty publication

- **WHEN** a job VM presents a placeholder after the offline dispatcher published an empty set
- **THEN** the lookup finds nothing

### Requirement: S29 Guest rules block traffic

Accepted guest rules SHALL block new forwarded IPv4 traffic in the Linux chain, and non-loopback
traffic plus job-user TCP and UDP in the macOS anchor.

- Formal: lean spec/lean/Grove/Firewall.lean Grove.Firewall.S29_linux
- Formal: lean spec/lean/Grove/Firewall.lean Grove.Firewall.S29_mac
- Verify: test TestSpec_OfflineFirewall
- Implementation: internal/sandbox/backend.go
- Implementation: internal/fleet/isolation.go
- Test-source: internal/sandbox/spec_offline_test.go

#### Scenario: A listing missing the drop rule

- **WHEN** a guest's rule listing lacks the forwarded-traffic block
- **THEN** the listing is not accepted

### Requirement: S30 An action is bound to its UID

An accepted exec or delete SHALL affect only the exact nonempty immutable UID requested, across
arbitrary name replacements and action interleavings.

- Formal: lean spec/lean/Grove/UIDAction.lean Grove.UIDAction.S30_action_bound
- Formal: lean spec/lean/Grove/UIDAction.lean Grove.UIDAction.S30_stale_refused
- Formal: lean spec/lean/Grove/UIDAction.lean Grove.UIDAction.S30_history_bound
- Formal: lean spec/lean/Grove/UIDAction.lean Grove.UIDAction.matching_nonvacuity
- Formal: lean spec/lean/Grove/UIDAction.lean Grove.UIDAction.read_then_act_counterexample
- Verify: test TestSpec_UIDAction
- Implementation: internal/sandbox/backend.go
- Test-source: internal/sandbox/uid_action_test.go

#### Scenario: The VM was replaced under the same name

- **WHEN** an exec names a UID and the VM of that name now has another UID
- **THEN** the exec is refused

### Requirement: S31 Job output is sealed

Job-controlled logs, artifacts and diagnostics of an offline job SHALL be refused unconditionally,
including historical content and nonempty attempted writes.

- Formal: lean spec/lean/Grove/JobOutput.lean Grove.JobOutput.S31_sealed
- Formal: lean spec/lean/Grove/JobOutput.lean Grove.JobOutput.S31_noninterference
- Formal: lean spec/lean/Grove/JobOutput.lean Grove.JobOutput.legacy_counterexample
- Verify: test TestSpec_JobOutput
- Implementation: internal/joboutput/policy.go
- Implementation: internal/dispatch/output.go
- Test-source: internal/server/output_conformance_test.go

#### Scenario: A log request for a sealed job

- **WHEN** a caller requests the logs of an offline job
- **THEN** no job-controlled byte is returned

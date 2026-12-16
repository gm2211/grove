# broker Specification

## Purpose

A job gets placeholders that the worker's broker swaps for real tokens on the way to fixed
upstreams. S8 concerns substitution only; see S28 in the offline capability for provider effects.

## Requirements

### Requirement: S8 The broker swaps safely

The broker SHALL write a real token only into Authorization or X-Api-Key, only for its kind's hosts,
only from a live entry and only for the job's own VM. Every other header SHALL leave exactly as the
job sent it.

- Formal: lean spec/lean/Grove/Broker.lean Grove.Broker.S8_inject_sound
- Formal: lean spec/lean/Grove/Broker.lean Grove.Broker.S8_other_headers_untouched
- Verify: test TestProxyInjectsAndMasks
- Verify: test TestProxyRefusals
- Verify: test TestProxyBindsPlaceholdersToTheirVM
- Verify: test TestSyncerWithoutASourceInstallsNothing
- Implementation: internal/broker/inject.go
- Implementation: internal/broker/store.go
- Implementation: internal/broker/sync.go
- Implementation: internal/broker/source.go
- Implementation: internal/broker/proxy.go
- Test-source: internal/broker/proxy_test.go
- Test-source: internal/broker/sync_test.go

#### Scenario: Another VM spends a placeholder

- **WHEN** a VM other than the job's presents the job's placeholder
- **THEN** no token is swapped in

#### Scenario: A placeholder in another header

- **WHEN** a placeholder appears outside Authorization and X-Api-Key
- **THEN** the header leaves unchanged

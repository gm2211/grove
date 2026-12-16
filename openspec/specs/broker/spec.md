# Credential broker

## Purpose

A job holds gph1_ placeholders; the broker on its worker swaps them for real tokens on the way
to a fixed set of upstreams.

## Requirements

### Requirement: S8 broker-swaps-safely

Grove SHALL ensure that the broker writes a real token only into Authorization or X-Api-Key,
only for its kind's hosts, only from a live entry, and only for the job's own VM. Every other
header leaves exactly as the job sent it.

#### Scenario: Cross-VM placeholder

- **WHEN** a different VM presents a valid placeholder
- **THEN** the broker refuses the substitution

S8. Attacker J. The last clause was open: dispatch.BrokerEntries never set Entry.Source, so
another VM on the same worker that learned a placeholder could spend it until the entry's lease
ended. Now the worker's broker binds each entry to its VM's bridge address when it installs it
(Syncer.bind, TartSources) and leaves out any it can't bind, and Store.Lookup refuses an entry
with no source (unbound_refused). The Lean model covers the lookup; that the bound address is
the VM's is covered by Go tests only (internal/broker/sync_test.go, source_test.go,
proxy_test.go).

- Formal: lean spec/lean/Grove/Broker.lean Grove.Broker.S8_inject_sound
- Formal: lean spec/lean/Grove/Broker.lean Grove.Broker.S8_other_headers_untouched
- Implementation: internal/broker/proxy.go
- Test-source: internal/broker/proxy_test.go
- Verify: test TestProxyBindsPlaceholdersToTheirVM
- Verify: test TestProxyInjectsAndMasks

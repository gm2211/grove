# broker Specification

## Purpose

A job gets placeholders that the worker's broker swaps for real tokens on the way to fixed
upstreams.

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

### Requirement: B1 The sites jobs reach are recorded for operators only

A worker's broker SHALL record the names of the sites that jobs reached beyond the base list, and
SHALL refuse none of them for it. Only an operator SHALL see them, as plain host names, never a
path, a job or a count, and the list SHALL be bounded.

- Formal: none (a bounded set of names and one scope check, with no state worth a model; pinned by the broker's and the server's tests)
- Verify: test TestProxyRecordsOtherSites
- Verify: test TestSites_NamesOnlyAndBounded
- Verify: test TestFleet_OtherSitesAreForOperators
- Implementation: internal/broker/sites.go
- Implementation: internal/broker/proxy.go
- Implementation: internal/cli/broker.go
- Implementation: internal/server/handlers_fleet.go
- Implementation: internal/server/handlers_update.go
- Test-source: internal/broker/sites_test.go
- Test-source: internal/server/handlers_update_test.go

#### Scenario: A reader asks for the fleet

- **WHEN** a credential with only the read scope lists the fleet
- **THEN** no site a job reached is in the answer

### Requirement: B2 A job's new placeholder is not refused for want of a sync

Before a worker's broker refuses a placeholder it does not know, it SHALL look it up again after a
fetch from the control plane that started after the request arrived, waiting out what is left of the
two-second gap between fetches and never skipping it. Requests that arrive before a fetch starts
SHALL share it.

- Formal: none (one pending fetch behind a lock and a minimum gap; the tests drive it with a fake clock)
- Verify: test TestProxyServesAnEntryThatAppearedJustAfterASync
- Verify: test TestResync_ManyUnknownPlaceholdersShareOneFetch
- Verify: test TestResync_ArrivingDuringAFetchGetsALaterOne
- Verify: test TestResync_ReturnsWhenItsContextIsCancelled
- Implementation: internal/broker/sync.go
- Implementation: internal/broker/proxy.go
- Implementation: internal/cli/broker.go
- Test-source: internal/broker/resync_test.go

#### Scenario: A job placed just after a sync

- **WHEN** a job spends its placeholder within two seconds of the broker's last sync
- **THEN** the broker syncs again when the gap allows and serves the request

### Requirement: B2 An update of the control plane loses no job's token

`grove serve` SHALL be able to restart onto a newer grove while jobs are pending or running, once it has
waited 30 minutes for a moment with none, by handing its broker entries to the process that takes its
place. The entries SHALL pass only through a pipe between the two, never through a file, a log, an
argument or the environment, and an entry that comes after they were copied SHALL be refused. It SHALL
NOT do so while a Mac waits on a join approval or a private job is pending or running.

- Formal: quint spec/quint/handover.qnt safe main=handoverFixed
- Formal: quint spec/quint/handover.qnt safe main=handoverBefore expect=fails
- Formal: quint spec/quint/handover.qnt noTokenLost main=handoverUnsealed expect=fails
- Verify: test TestServeHandover_TheNextProcessHasTheTokens
- Verify: test TestServeHandover_AFailureBeforeStoppingChangesNothing
- Verify: test TestServeHandover_StopsAnsweringBeforeItIsReplaced
- Verify: test TestServeGate_WaitsForIdleThenGoesAheadOnlyWhenSafe
- Verify: test TestRegistryHandover_CarriesEveryEntryAndTakesNoMore
- Verify: test TestRegistryHandover_RefusesWhatItCannotCarry
- Implementation: internal/broker/handover.go
- Implementation: internal/broker/registry.go
- Implementation: internal/cli/serve_handover.go
- Implementation: internal/cli/serve.go
- Implementation: internal/dispatch/service.go
- Test-source: internal/broker/handover_test.go
- Test-source: internal/cli/serve_handover_test.go

#### Scenario: A release comes out while the queue is never empty

- **WHEN** jobs on private repositories have been waiting for the 30 minutes since `grove serve` could update
- **THEN** it restarts onto the release, and those jobs still clone when their turn comes

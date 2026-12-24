## MODIFIED Requirements

### Requirement: S25 A worker's test job is the control plane's own

A worker's test job SHALL be the control plane's fixed one-line job pinned to one Nomad node it
chose from Orchard's VMs on the requesting worker, with no payload, meta, env, image or node name
from the request. It SHALL never be a dispatched job, SHALL always be purged, and a worker SHALL get
at most one run at a time and one per 10 minutes.

- Formal: none (request handling and rate limits, covered by Go tests)
- Verify: test TestProbeJobIsOneFixedCommandOnOneNode
- Verify: test TestRun_OneVMPassesAndTheJobIsPurged
- Verify: test TestRun_NeverTouchesAnotherWorkersVMsOrSealedGPUOrStoppedOnes
- Verify: test TestRequest_DedupesRateLimitsAndOneRunPerWorker
- Verify: test TestRun_AnAcceptedJobGetsTimeToPullItsImage
- Verify: test TestRunNomadProbe
- Verify: test TestBrokerEntries_ProbeIsTheBoundWorkersOwn
- Verify: test TestBrokerEntries_ProbeNeverForGPUNodesOrUnboundCredentials
- Implementation: internal/nomadprobe/prober.go
- Implementation: internal/install/nomadjoin.go
- Implementation: internal/server/handlers_broker_probe.go
- Implementation: nomad/jobs/probe.nomad.hcl
- Test-source: internal/nomadprobe/prober_test.go
- Test-source: internal/install/nomadjoin_test.go
- Test-source: internal/server/handlers_broker_probe_test.go
- Test-source: nomad/jobs/probe_test.go

#### Scenario: A worker asks twice

- **WHEN** a worker sends a second probe request within 10 minutes of a passing run
- **THEN** no second run starts

#### Scenario: An unbound credential asks

- **WHEN** a credential not bound to a worker machine sends a probe request
- **THEN** it gets no answer

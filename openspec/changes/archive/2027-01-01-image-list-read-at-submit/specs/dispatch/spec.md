## MODIFIED Requirements

### Requirement: S11 A job's image is allow-listed and pinned

A shared-pool job's image SHALL be its pool's runner image or a digest-pinned image its pool allows,
chosen by the control plane, which pins a tag to its digest at submit or refuses the job. A job
SHALL NOT leave its pool for one of another OS, and the clone token SHALL run only in the runner
image or the root source task. The images a pool allows SHALL be those its fleet.yaml lists when the
job is submitted, or the last list that loaded while the file does not.

- Verify: test TestSubmit_ReadsTheImageAllowListAtEachSubmit
- Verify: test TestAllowedImagesFollowsTheFleetFile
- Verify: test TestSubmit_CallerMetaImageIsNeverForwarded
- Verify: test TestSubmit_RejectsEnvironmentThePoolCannotHonour
- Verify: test TestSubmit_PinsAnEnvironmentTagToItsDigest
- Verify: test TestSubmit_RejectsATagItCannotResolve
- Verify: test TestFallback_EnvironmentNeverFallsBack
- Verify: test TestValidateEnvironmentImage
- Verify: test TestDispatchAsksForAJobImage
- Implementation: internal/cli/dispatch.go
- Implementation: internal/cli/serve.go
- Implementation: internal/dispatch/environment.go
- Implementation: internal/dispatch/fallback.go
- Implementation: internal/dispatch/placement.go
- Implementation: internal/dispatch/service.go
- Implementation: internal/registryauth/resolve.go
- Test-source: internal/dispatch/environment_test.go
- Test-source: internal/dispatch/environment_tag_test.go
- Test-source: internal/cli/dispatch_test.go
- Test-source: internal/cli/serve_images_test.go

#### Scenario: A caller names its own image in meta

- **WHEN** a build request carries meta.image
- **THEN** the value is not forwarded and the task runs the pool's runner image

#### Scenario: An unresolvable tag

- **WHEN** an environment image tag cannot be resolved to a digest
- **THEN** the job is rejected naming the image

#### Scenario: An image allowed while grove runs

- **WHEN** the operator adds an image to a pool's `environments.allow` and a job naming it is submitted
- **THEN** the job runs in it, and `grove serve` was not restarted

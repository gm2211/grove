# No VM goes from under a job

A VM that no longer matched fleet.yaml already waited for its job. Every other way of deleting a
busy VM still killed it: a paused or snoozed Mac, a smaller pool, a changed selector, a removed pool,
and the TTL. F6 now covers the VMs no longer wanted and gains tests for them; VMs deleted for safety,
and those of a worker grove no longer sees, still go at once.

L7 gains the replacement before the TTL: `fleet.qnt` now runs jobs, and `fleetTTLOnly` (the drain two
minutes ahead, nothing more) cuts one off. The drain alone is checked as `fleetTTLBackstop`, whose
four-failure twin `fleetTTLDrainDown` still fails. `alwaysComesBack` gains its negative control,
`fleetNoRecreate`.

S4 keeps its statement and gains a negative control, `identityLaxRollCall`: a roll call that only
asks whether a VM of the node's name exists leaves a second claim on it eligible.

L10, S3, L8 and L9 keep their statements and results. Their models' text changed only because
`fleet.qnt` gained jobs and `enrol.qnt` the `checkClaims` switch, set in every instance their
properties are checked in.

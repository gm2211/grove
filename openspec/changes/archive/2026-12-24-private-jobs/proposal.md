# Private jobs: an offline VM, sealed frames and keys only in memory

Private jobs (docs/PRIVATE-JOBS.md) run a local model on words only their caller may read. This adds
`network: offline` pools, the frame format, the in-memory key store and admission, with their Lean
model (S26, S27) and fleet F6.

`fleet.qnt` gains a `rebuild` constant so that L10 has a negative control (`fleetNoRebuild`, where
Plan never rebuilds an unhealthy VM and `unhealthyIsRebuilt` fails). Every existing instance sets
`rebuild = true`, so L7's and L10's properties and results are unchanged; only their text moved.

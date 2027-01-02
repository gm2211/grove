# A private VM goes only to a Mac that has the models

A pool with `privateModels` ran on every worker, so a Mac with no model folder got a private VM that
could answer nothing. Orchard also gives each Mac two VM slots, which the shared macOS and Linux VMs
already fill, so a private VM would have waited forever. A worker Mac that has something in
`/Users/Shared/grove-models` now says so with the label `private-models=true` and offers a third
slot, and a private pool selects that label by itself.

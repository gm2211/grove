# A private pool turns on Orchard's folder sharing

A private VM mounts `/Users/Shared/grove-models`, which Orchard refuses unless its controller runs
with `--insecure-allow-host-dirs` and its cluster settings allow the folder. Grove rendered the flag
only for a `hostXcode` pool, and docs/PRIVATE-JOBS.md named neither. The rendered unit now carries
the flag for a pool with `privateModels` too, and the docs give the read-only rule to add.

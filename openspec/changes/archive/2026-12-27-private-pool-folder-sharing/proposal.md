# A private pool allows its own model folder in Orchard

A private VM mounts `/Users/Shared/grove-models`, which Orchard refuses unless its controller runs
with `--insecure-allow-host-dirs` and a policy allows the folder. The policy could only be added to
Orchard's cluster settings with an admin login, and grove keeps none. Orchard now takes policies on
the controller's command line (gm2211/orchard#15), and grove adds the folder's read-only one, and
the flag, when fleet.yaml has a `privateModels` pool. An Orchard that doesn't know the option is
updated first and never started with it.

# Ship Specify and its tools in the job images

The Linux runner image and the macOS worker image now carry Specify and every tool it runs, pinned
and moved to each new Specify release by `images/formal-tools/update.py` (release R4, R5).

The runner image grew by several gigabytes, so a worker's test job gets longer to pull it once Nomad
has accepted the job. That binds two more tests and the worker's own wait (`nomadjoin.go`) to
dispatch S25. Its SHALL text, scenarios and existing links are unchanged.

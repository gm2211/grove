// One shared VM slot of a pool over its lifetimes (L7, L10 in spec/README.md):
// fleet.Reconciler.Plan/Apply (internal/fleet/reconcile.go: create the missing VM, rebuild one
// that failed or boot-loops once FailedVMRetry has passed since it was created; replace a VM
// nearing its TTL once it is idle, draining its node while it isn't, replace.go), the TTL drain in
// fleet.Reconciler.RollCall (internal/fleet/rollcall.go: drain the node ttlDrainLead before
// Orchard recycles the VM at its TTL, the backstop), Orchard's TTL recycle, and Nomad placing jobs
// that run for jobLen units.
//
// Units of 30s (one grove serve tick). The pool's TTL is ttl units, ttlDrainLead = 2m = 4 units,
// FailedVMRetry = 10m = 20 units (scaled down to `retry` here: only its order relative to the TTL
// matters; LoginSessionRetry = 1h, for a macOS VM that failed only because its worker user has no
// login session, is the same finite wait, longer). DrainNode may fail on up to drainFails ticks in a row.
module fleet {
  const ttl: int
  const retry: int
  const lead: int
  const drainFails: int
  const badBoots: int        // how many boots in a row go wrong (failed or boot loop)
  const rebuild: bool        // Plan rebuilds an unhealthy VM (false: the L10 negative control)
  const recreate: bool       // Plan creates a VM again once it is gone (false: an L7 negative control)
  const replaceLead: int     // how long before the TTL Plan replaces a VM (ttlReplaceLead); 0: never
  const jobLen: int          // how long a job runs (Nomad stops one at the drain's deadline)

  var vm: str        // "none" | "booting" | "running" | "unhealthy" | "recycling"
  var age: int       // units since the VM was created (capped at ttl)
  var node: str      // "none" | "eligible" | "drained"
  var jobOnDying: bool   // Nomad placed a job on a VM Orchard was already recycling
  var failsLeft: int
  var badLeft: int
  var ran: Set[str]
  var job: int       // units the VM's job has left (0: idle)
  var cut: bool      // Orchard recycled a VM with a job still running
  var born: bool     // Plan has created the slot's VM once

  pure val controllers = Set("F", "R", "B")

  action init = all {
    vm' = "none", age' = 0, node' = "none", jobOnDying' = false,
    failsLeft' = drainFails, badLeft' = badBoots, ran' = Set(),
    job' = 0, cut' = false, born' = false,
  }

  // Plan/Apply: create the missing VM; rebuild an unhealthy one once it is old enough; replace one
  // nearing its TTL, at once when idle, else drain its node and leave it (DrainNodeToReplace may
  // fail). Deletes come before creates.
  action reconcile = {
    val missing = vm == "none" and (recreate or not(born))
    val due = replaceLead > 0 and vm == "running" and age >= ttl - replaceLead
    all {
      not(ran.contains("F")), ran' = ran.union(Set("F")),
      any {
        all { missing or (vm == "unhealthy" and rebuild and age >= retry) or (due and job == 0),
              vm' = "booting", age' = 0, node' = "none", born' = true, failsLeft' = failsLeft },
        all { due, job > 0, node == "eligible", vm' = vm, age' = age, born' = born,
              any {
                all { node' = "drained", failsLeft' = drainFails },
                all { failsLeft > 0, node' = node, failsLeft' = failsLeft - 1 },
              } },
        all { not(missing), not(vm == "unhealthy" and rebuild and age >= retry),
              not(due and (job == 0 or node == "eligible")),
              vm' = vm, age' = age, node' = node, born' = born, failsLeft' = failsLeft },
      },
      jobOnDying' = jobOnDying, badLeft' = badLeft, job' = job, cut' = cut,
    }
  }

  // the VM boots and enrols (enrol.qnt covers how), or it fails or boot-loops
  action boot = all {
    not(ran.contains("B")), ran' = ran.union(Set("B")),
    any {
      all { vm == "booting", vm' = "running", node' = "eligible", badLeft' = badLeft },
      all { vm == "booting", badLeft > 0, vm' = "unhealthy", node' = node, badLeft' = badLeft - 1 },
      all { vm != "booting", vm' = vm, node' = node, badLeft' = badLeft },
    },
    age' = age, jobOnDying' = jobOnDying, failsLeft' = failsLeft, job' = job, cut' = cut, born' = born,
  }

  // RollCall's TTL drain: within lead of the TTL, drain the eligible node (DrainNode may fail)
  action rollCall = all {
    not(ran.contains("R")), ran' = ran.union(Set("R")),
    val due = vm == "running" and node == "eligible" and age >= ttl - lead
    any {
      all { due, node' = "drained", failsLeft' = drainFails },
      all { due, failsLeft > 0, node' = node, failsLeft' = failsLeft - 1 },
      all { not(due), node' = node, failsLeft' = failsLeft },
    },
    vm' = vm, age' = age, jobOnDying' = jobOnDying, badLeft' = badLeft, job' = job, cut' = cut, born' = born,
  }

  // Orchard recycles the VM at its TTL: its shutdown script waits for nothing, so a job still
  // running is cut off
  action recycle = all {
    vm == "running", age >= ttl, vm' = "recycling",
    cut' = (cut or job > 0), job' = 0,
    age' = age, node' = node, jobOnDying' = jobOnDying, failsLeft' = failsLeft, badLeft' = badLeft, ran' = ran,
    born' = born,
  }
  action gone = all {
    vm == "recycling", vm' = "none", node' = "none", age' = 0,
    jobOnDying' = jobOnDying, failsLeft' = failsLeft, badLeft' = badLeft, ran' = ran,
    job' = job, cut' = cut, born' = born,
  }

  // Nomad places a job on an eligible node
  action place = all {
    node == "eligible",
    jobOnDying' = (jobOnDying or vm == "recycling"),
    job' = if (job == 0 and vm == "running") jobLen else job,
    vm' = vm, age' = age, node' = node, failsLeft' = failsLeft, badLeft' = badLeft, ran' = ran,
    cut' = cut, born' = born,
  }

  action tick = all {
    ran == controllers, ran' = Set(),
    age' = if (vm != "none" and age < ttl) age + 1 else age,
    vm' = vm, node' = node, jobOnDying' = jobOnDying, failsLeft' = failsLeft, badLeft' = badLeft,
    job' = if (job > 0) job - 1 else 0, cut' = cut, born' = born,
  }

  action step = any { reconcile, boot, rollCall, recycle, gone, place, tick }

  // L7 (safety half): no job lands on a VM whose recycle has begun: the TTL drain came first.
  val noJobOnRecyclingVM = not(jobOnDying)
  val drainedBeforeRecycle = vm == "recycling" implies node != "eligible"
  // L7 (the replacement): no job is cut off by the TTL, given it is no longer than what is left of
  // replaceLead after the drain's failed tries.
  val noJobCutByTTL = not(cut)

  temporal fairness = all {
    weakFair(reconcile, (vm, age, node, jobOnDying, failsLeft, badLeft, ran, job, cut, born)),
    weakFair(boot, (vm, age, node, jobOnDying, failsLeft, badLeft, ran, job, cut, born)),
    weakFair(rollCall, (vm, age, node, jobOnDying, failsLeft, badLeft, ran, job, cut, born)),
    weakFair(recycle, (vm, age, node, jobOnDying, failsLeft, badLeft, ran, job, cut, born)),
    weakFair(gone, (vm, age, node, jobOnDying, failsLeft, badLeft, ran, job, cut, born)),
    weakFair(tick, (vm, age, node, jobOnDying, failsLeft, badLeft, ran, job, cut, born)),
  }
  // L7 (liveness half) and L10: whatever happens to it (TTL recycle, failed boot, boot loop), the
  // pool's slot always gets a running VM with an eligible node again.
  temporal alwaysComesBack = fairness implies always(eventually(vm == "running" and node == "eligible"))
  // L10: an unhealthy VM is rebuilt.
  temporal unhealthyIsRebuilt = fairness implies always(vm == "unhealthy" implies eventually(vm == "booting"))
}

module fleetTTL { import fleet(ttl = 16, retry = 6, lead = 4, drainFails = 3, badBoots = 2, rebuild = true, recreate = true, replaceLead = 8, jobLen = 5).* }
// The TTL drain alone (nothing tells which VMs are busy) needs one success in its 4 ticks.
module fleetTTLBackstop { import fleet(ttl = 12, retry = 6, lead = 4, drainFails = 3, badBoots = 0, rebuild = true, recreate = true, replaceLead = 0, jobLen = 1).* }
// 4 failures in a row let a job land (expected to FAIL).
module fleetTTLDrainDown { import fleet(ttl = 12, retry = 6, lead = 4, drainFails = 4, badBoots = 0, rebuild = true, recreate = true, replaceLead = 0, jobLen = 1).* }
// Before: only the TTL drain, so a job longer than ttlDrainLead is cut off (expected to FAIL).
module fleetTTLOnly { import fleet(ttl = 16, retry = 6, lead = 4, drainFails = 3, badBoots = 0, rebuild = true, recreate = true, replaceLead = 0, jobLen = 5).* }
// Plan never creates the VM again: the first recycle leaves the slot empty (expected to FAIL).
module fleetNoRecreate { import fleet(ttl = 12, retry = 6, lead = 4, drainFails = 3, badBoots = 0, rebuild = true, recreate = false, replaceLead = 0, jobLen = 1).* }
// Plan never rebuilds an unhealthy VM: one bad boot leaves the slot unhealthy for good (expected to FAIL).
module fleetNoRebuild { import fleet(ttl = 12, retry = 6, lead = 4, drainFails = 3, badBoots = 1, rebuild = false, recreate = true, replaceLead = 0, jobLen = 1).* }

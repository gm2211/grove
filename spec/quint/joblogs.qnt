// A sealed or private job's log on the control plane (I9 in spec/README.md): Nomad's client garbage
// collector (keepUsageBelowThreshold in nomad's client/gc.go), HealNomadSandboxClient in
// internal/install/nomadclientheal.go with its gate in internal/cli/serve_controller_heal.go, and
// Logs in internal/dispatch/service.go.
//
// Jobs are numbered in the order they end. The disk's use is the adversary's: it changes at any
// time to any value. Nomad looks when a job ends and whenever it likes: over the disk threshold it
// deletes every finished allocation, and over maxAllocs the oldest ones.
module joblogs {
  const heals: bool      // grove serve moves an old client to the new settings
  const gated: bool      // ... only while no sealed or private job runs
  const honest: bool     // a deleted log is reported as gone

  pure val oldThreshold = 80   // Nomad's default gc_disk_usage_threshold
  pure val newThreshold = 100  // nomadSandboxClientGC
  pure val maxAllocs = 3       // gc_max_allocs, 50 in the code
  pure val maxJobs = 6
  pure val diskUses = Set(50, 87, 100)

  var threshold: int     // what the running client was started with
  var file: str          // the config on disk: "old" | "new"
  var heal: str          // "todo" | "restarted" | "done" | "putBack"
  var disk: int
  var running: bool      // a job runs through the client
  var ended: int         // jobs that ended so far
  var healedAt: int      // ended, when the new settings took effect
  var logs: Set[int]
  var cut: bool          // a restart hit a running job
  var answer: str        // the last read: "none" | "log" | "gone" | "empty"

  action init = all {
    threshold' = oldThreshold, file' = "old", heal' = "todo", disk' = 50, running' = false,
    ended' = 0, healedAt' = 0, logs' = Set(), cut' = false, answer' = "none",
  }

  // What is left of finished logs ls after one look of the collector, with n jobs running.
  def collect(ls: Set[int], n: int, use: int): Set[int] =
    if (use > threshold) Set()
    else ls.filter(i => ls.filter(k => k >= i).size() + n <= maxAllocs)

  action jobStarts = all {
    not(running), ended < maxJobs, running' = true,
    logs' = collect(logs, 1, disk),
    threshold' = threshold, file' = file, heal' = heal, disk' = disk, ended' = ended,
    healedAt' = healedAt, cut' = cut, answer' = answer,
  }

  action jobEnds = all {
    running, running' = false, ended' = ended + 1,
    logs' = collect(logs.union(Set(ended + 1)), 0, disk),
    threshold' = threshold, file' = file, heal' = heal, disk' = disk, healedAt' = healedAt,
    cut' = cut, answer' = answer,
  }

  action diskChanges = all {
    nondet use = diskUses.oneOf()
    all { disk' = use, logs' = collect(logs, if (running) 1 else 0, use) },
    threshold' = threshold, file' = file, heal' = heal, running' = running, ended' = ended,
    healedAt' = healedAt, cut' = cut, answer' = answer,
  }

  // grove serve writes the new settings and restarts the client.
  action restart = all {
    heals, heal == "todo", gated implies not(running),
    file' = "new", threshold' = newThreshold, healedAt' = ended, heal' = "restarted",
    cut' = (cut or running),
    disk' = disk, running' = running, ended' = ended, logs' = logs, answer' = answer,
  }

  // The client came up healthy, or it didn't and gets its old config back.
  action settle = all {
    heal == "restarted",
    nondet healthy = Set(true, false).oneOf()
    all {
      heal' = if (healthy) "done" else "putBack",
      file' = if (healthy) "new" else "old",
      threshold' = if (healthy) newThreshold else oldThreshold,
    },
    disk' = disk, running' = running, ended' = ended, healedAt' = healedAt, logs' = logs,
    cut' = cut, answer' = answer,
  }

  action read = all {
    ended > 0,
    nondet i = 1.to(ended).oneOf()
    answer' = if (logs.contains(i)) "log" else if (honest) "gone" else "empty",
    threshold' = threshold, file' = file, heal' = heal, disk' = disk, running' = running,
    ended' = ended, healedAt' = healedAt, logs' = logs, cut' = cut,
  }

  action step = any { jobStarts, jobEnds, diskChanges, restart, settle, read }

  def newest(i: int): bool = i > ended - (maxAllocs - 1)

  // --- I9 ---
  // Once healed, the log of a job that ended since is there while it is among the newest, whatever
  // the disk's use was.
  val newestLogsKept = heal == "done" implies
    1.to(ended).forall(i => (i > healedAt and newest(i)) implies logs.contains(i))
  // The same without the heal, for the client an older grove set up.
  val newestLogsAlwaysKept = 1.to(ended).forall(i => newest(i) implies logs.contains(i))
  // The number of kept logs is bounded.
  val bounded = logs.size() <= maxAllocs
  val noJobCut = not(cut)
  // A client that wasn't healthy runs its old config again, and the file says what it runs.
  val fileIsWhatRuns = (file == "new") == (threshold == newThreshold)
  val putBackIsOld = heal == "putBack" implies file == "old"
  val neverCalledEmpty = answer != "empty"

  val safe = newestLogsKept and bounded and noJobCut and fileIsWhatRuns and putBackIsOld and neverCalledEmpty
}

module joblogsFixed { import joblogs(heals = true, gated = true, honest = true).* }
// Before: Nomad's default threshold, and a deleted log read as an empty one.
module joblogsBefore { import joblogs(heals = false, gated = true, honest = false).* }
// The gate's negative control: a restart whenever grove looks.
module joblogsUngated { import joblogs(heals = true, gated = false, honest = true).* }

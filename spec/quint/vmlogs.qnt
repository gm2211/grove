// An ended job's log on a shared VM (I10 in spec/README.md): Nomad's client garbage collector
// (keepUsageBelowThreshold in nomad's client/gc.go) with the settings of nomadGCConfig in
// internal/fleet/scripts.go, and what an ended job leaves behind (the end of run.sh and the macOS
// cleanup.sh in nomad/jobs/{build,agent,shell}.nomad.hcl).
//
// Sizes are percent of the VM's disk. The image's is the one measured on the Linux VM on 2026-12-31.
// A job's build takes `build` while it runs; the adversary picks whether a job builds at all. A
// bigger image or build than these can still cost logs: grove then reports them as gone (I9).
module vmlogs {
  const threshold: int   // gc_disk_usage_threshold
  const cleaned: bool    // an ended job's checkout and build output are deleted

  pure val image = 82
  pure val build = 10
  pure val log = 1
  pure val maxAllocs = 3 // gc_max_allocs, 50 in the code
  pure val maxJobs = 6

  var running: int       // -1: no job runs; else what the running job wrote so far
  var ended: int         // jobs that ended so far, numbered in that order
  var kept: int -> int   // each ended job still there, and what it left beside its log

  def used(ls: int -> int, now: int): int =
    image + (if (now > 0) now else 0) + ls.keys().fold(0, (sum, i) => sum + log + ls.get(i))

  // What is left after one look of the collector: nothing over the disk threshold, else the newest.
  def collect(ls: int -> int, now: int): int -> int = {
    val slots = if (now >= 0) maxAllocs - 1 else maxAllocs
    if (used(ls, now) > threshold) Map()
    else ls.keys().filter(i => ls.keys().filter(k => k >= i).size() <= slots).mapBy(i => ls.get(i))
  }

  action init = all { running' = -1, ended' = 0, kept' = Map() }

  action jobStarts = all {
    running == -1, ended < maxJobs,
    running' = 0, ended' = ended, kept' = collect(kept, 0),
  }

  action jobBuilds = all {
    running == 0,
    running' = build, ended' = ended, kept' = collect(kept, build),
  }

  action jobEnds = all {
    running >= 0,
    running' = -1, ended' = ended + 1,
    kept' = collect(kept.put(ended + 1, if (cleaned) 0 else running), -1),
  }

  action step = any { jobStarts, jobBuilds, jobEnds }

  // --- I10 ---
  // The newest ended jobs' logs are there.
  val newestLogsKept = 1.to(ended).forall(i => i > ended - (maxAllocs - 1) implies kept.keys().contains(i))
  val bounded = kept.keys().size() <= maxAllocs
  val neverFull = used(kept, running) <= 100

  val safe = newestLogsKept and bounded and neverFull
}

module vmlogsFixed { import vmlogs(threshold = 95, cleaned = true).* }
// Before: Nomad's default threshold, and every job left its build behind.
module vmlogsBefore { import vmlogs(threshold = 80, cleaned = false).* }
// Negative controls: each half of the change without the other.
module vmlogsOnlyThreshold { import vmlogs(threshold = 95, cleaned = false).* }
module vmlogsOnlyCleaned { import vmlogs(threshold = 80, cleaned = true).* }

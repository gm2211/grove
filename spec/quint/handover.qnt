// `grove serve` updating itself while jobs wait or run (B2 in spec/README.md): Registry.Seal and
// Restore in internal/broker/handover.go, handOver and takeOver in internal/cli/serve_handover.go.
//
// Jobs' tokens live in serve's memory only. A submit first puts the job's token in the registry and
// answers later. An update copies the registry into a pipe, stops answering requests, and starts the
// next serve in its place, which reads the pipe. Submits may come between any two of those steps.
module handover {
  const hands: bool   // the registry goes to the next serve (else it starts empty)
  const seals: bool   // ... and takes no token once it was copied

  pure val jobs = 1.to(3)

  var phase: str        // "serving" | "copied" | "stopped"
  var held: Set[int]    // jobs whose token this serve's registry holds
  var pipe: Set[int]
  var accepted: Set[int]  // jobs grove said yes to and that have not ended
  var refused: Set[int]
  var updates: int

  action init = all {
    phase' = "serving", held' = Set(), pipe' = Set(), accepted' = Set(), refused' = Set(), updates' = 0,
  }

  action submit = all {
    phase != "stopped",
    nondet j = jobs.oneOf()
    all {
      not(accepted.contains(j)),
      if (phase == "copied" and seals) all { refused' = refused.union(Set(j)), held' = held, accepted' = accepted }
      else all { held' = held.union(Set(j)), accepted' = accepted.union(Set(j)), refused' = refused },
    },
    phase' = phase, pipe' = pipe, updates' = updates,
  }

  action jobEnds = all {
    accepted.size() > 0,
    nondet j = accepted.oneOf()
    all { accepted' = accepted.exclude(Set(j)), held' = held.exclude(Set(j)) },
    phase' = phase, pipe' = pipe, refused' = refused, updates' = updates,
  }

  action copy = all {
    phase == "serving", updates < 2,
    phase' = "copied", pipe' = if (hands) held else Set(),
    held' = held, accepted' = accepted, refused' = refused, updates' = updates,
  }

  action stop = all {
    phase == "copied", phase' = "stopped",
    held' = held, pipe' = pipe, accepted' = accepted, refused' = refused, updates' = updates,
  }

  // The old process and its memory are gone; the new one has what it read. Entries of jobs that
  // ended meanwhile go on its next broker poll (service.BrokerEntries).
  action replace = all {
    phase == "stopped", phase' = "serving",
    held' = pipe.intersect(accepted), pipe' = Set(), updates' = updates + 1,
    accepted' = accepted, refused' = refused,
  }

  action step = any { submit, jobEnds, copy, stop, replace }

  // --- B2 ---
  // Every job grove accepted has its token, whenever serve answers a broker.
  val noTokenLost = phase != "stopped" implies accepted.subseteq(held)
  // Once an update is over no copy of a token is left behind.
  val noCopyLeft = phase == "serving" implies pipe == Set()

  val safe = noTokenLost and noCopyLeft
}

module handoverFixed { import handover(hands = true, seals = true).* }
// Before: a restart forgot every token, so serve could update only with no job around.
module handoverBefore { import handover(hands = false, seals = true).* }
// Negative control: a submit between the copy and the restart.
module handoverUnsealed { import handover(hands = true, seals = false).* }

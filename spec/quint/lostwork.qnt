// What an ended shared-pool job says about its ./artifacts (A2 in spec/README.md):
// collectSharedArtifacts in internal/dispatch/shared_artifacts.go. The adversary picks whether the
// job left work, whether Nomad deletes the job's directory (a full disk), and when, and which listings
// fail because the connection dropped.
module lostwork {
  const checksDir: bool    // a missing ./artifacts is checked against the job's own directory
  const reports: bool      // a copy that failed for another reason is put on the job

  pure val tries = 3

  var left: bool           // the job left files in ./artifacts
  var there: bool          // its directory is still on the VM
  var tried: int
  var dropped: int         // tries that met a dropped connection
  var verdict: str         // "" while open; "copied", "nothing" or "lost"

  action init = all {
    nondet l = Set(true, false).oneOf()
    left' = l,
    there' = true, tried' = 0, dropped' = 0, verdict' = "",
  }

  action vmDeletes = all {
    there, verdict == "",
    there' = false,
    left' = left, tried' = tried, dropped' = dropped, verdict' = verdict,
  }

  action answered = all {
    verdict == "", tried < tries,
    tried' = tried + 1,
    verdict' = if (there and left) "copied"
      else if (not(there) and checksDir) "lost"
      else "nothing",
    left' = left, there' = there, dropped' = dropped,
  }

  action connectionDrops = all {
    verdict == "", tried < tries,
    tried' = tried + 1, dropped' = dropped + 1,
    verdict' = if (tried + 1 < tries) "" else if (reports) "lost" else "nothing",
    left' = left, there' = there,
  }

  action step = any { vmDeletes, answered, connectionDrops }

  // --- A2 ---
  // Lost work never reads as no work.
  val lostIsSaid = (verdict == "nothing") implies not(left)
  // And a job is called lost only when something went wrong.
  val noFalseAlarm = (verdict == "lost") implies (not(there) or dropped == tries)
  val honest = lostIsSaid and noFalseAlarm
}

module lostworkFixed { import lostwork(checksDir = true, reports = true).* }
// Before: a missing directory read as a job that left nothing, and any other failure was only logged.
module lostworkBefore { import lostwork(checksDir = false, reports = false).* }
// Negative controls: each half without the other.
module lostworkOnlyDir { import lostwork(checksDir = true, reports = false).* }
module lostworkOnlyReports { import lostwork(checksDir = false, reports = true).* }

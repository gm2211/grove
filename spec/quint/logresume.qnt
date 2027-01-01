// Reading a running job's log in pieces (A3 in spec/README.md): handleJobLogsNDJSON in
// internal/server/handlers_jobs.go. Every request reads stdout and stderr from their start, side by
// side, so the adversary picks how the two are merged each time. A line counts as one byte.
module logresume {
  const perStream: bool    // the reader resumes each stream from its own offset

  pure val maxLines = 3

  var out: int             // lines the job wrote to stdout so far
  var err: int
  var since: int           // where a reader with one offset for both resumes
  var sinceOut: int
  var sinceErr: int
  var gotOut: int -> int   // how often each stdout line reached the reader
  var gotErr: int -> int
  var done: bool           // the job ended and the reader read once more after that

  action init = all {
    out' = 0, err' = 0, since' = 0, sinceOut' = 0, sinceErr' = 0,
    gotOut' = 1.to(maxLines).mapBy(_ => 0), gotErr' = 1.to(maxLines).mapBy(_ => 0),
    done' = false,
  }

  action writes = all {
    not(done),
    any {
      all { out < maxLines, out' = out + 1, err' = err },
      all { err < maxLines, err' = err + 1, out' = out },
    },
    since' = since, sinceOut' = sinceOut, sinceErr' = sinceErr,
    gotOut' = gotOut, gotErr' = gotErr, done' = done,
  }

  action got(skipOut: int, skipErr: int): bool = all {
    gotOut' = gotOut.keys().mapBy(i => gotOut.get(i) + (if (i > skipOut and i <= out) 1 else 0)),
    gotErr' = gotErr.keys().mapBy(i => gotErr.get(i) + (if (i > skipErr and i <= err) 1 else 0)),
  }

  // One request. `last` is the read after the job ended.
  action reads(last: bool): bool = all {
    not(done),
    if (perStream) got(sinceOut, sinceErr) else {
      // Of the first `since` lines of this merge, `i` are stdout's.
      nondet i = 0.to(out).filter(i => i <= since and since - i <= err).oneOf()
      got(i, since - i)
    },
    since' = out + err, sinceOut' = out, sinceErr' = err,
    out' = out, err' = err, done' = last,
  }

  action step = any { writes, reads(false), reads(true) }

  // --- A3 ---
  val neverTwice = gotOut.keys().forall(i => gotOut.get(i) <= 1 and gotErr.get(i) <= 1)
  val nothingMissed = done implies and {
    1.to(out).forall(i => gotOut.get(i) >= 1),
    1.to(err).forall(i => gotErr.get(i) >= 1),
  }
  val complete = neverTwice and nothingMissed
}

module logresumeFixed { import logresume(perStream = true).* }
// Before: one offset over both streams, in the order that one request read them.
module logresumeBefore { import logresume(perStream = false).* }

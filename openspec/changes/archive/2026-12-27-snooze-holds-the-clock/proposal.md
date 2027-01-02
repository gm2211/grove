# Show that a snoozed job could be lost

L4 says a job queued only behind a snooze is never failed for it. Its `neverLost` check, that such a
job is not timed out either, had nothing showing it can fail. L4 gains that control:
`dispatchClockRuns`, where a snooze does not push the job's pending clock past its end, so the job
outlives its pending timeout and is called lost.

L3 and L4 keep their statements. `dispatch.qnt` gained the `holdsClock` switch, set to the old
behaviour in every instance that existed before, so their results are unchanged.

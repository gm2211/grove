# Private jobs, wired

The private-jobs change built the parts; this one runs them. `JobRequest.Private` is admitted and
dispatched with its key and sealed input held only in grove serve's memory; the operator-only
`POST /private/take` hands them to the job's runner once (S7 gains `/private/`); `grove sandbox
run` makes a RAM disk in the offline macOS VM, pushes the key, the input and grove's own binary on
the exec channel's stdin, and keeps only frame lines of the output; `grove private-guest` runs the
model server on loopback under a Seatbelt profile and prints only sealed frames; and
`privateModels` in fleet.yaml shares `/Users/Shared/grove-models` read-only (F7).

S26 and S27 keep their statements and gain the tests and files that now hold them.

L3 and L5 keep their statements and gain tests and a negative control each: `dispatchRunForever`
(a run that never ends keeps its job running) and `attemptsNoBudget` (a runner that starts a fresh
attempt record on every rerun reruns a job forever). Every other instance sets the new constant to
its old behaviour, so their results are unchanged.

S5, S5b and S6 keep their statements: `Auth.lean` gained the `/private/` route, which changes the
text their theorems are proved over, not what they say. L4 and S2 keep theirs too: `dispatch.qnt`
and `attempts.qnt` gained the `runEnds` and `budget` switches for the L3 and L5 controls, set to
the old behaviour in every instance their properties are checked in.

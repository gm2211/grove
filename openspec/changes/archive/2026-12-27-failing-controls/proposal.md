# Every model property has a control that makes it fail

Two properties still had no model in which they fail, so nothing showed their checks could catch a
bug: S2's `accounting` and L11's `terminates`. Each now has a control instance, and L11 has the Go
test of the budget that ends it:

- `attemptsNoBudget` (attempts.qnt, already the control of L5): a fresh attempt record on every
  rerun breaks the three-attempt accounting.
- `rescheduleNoBudget` (reschedule.qnt): with no attempt budget, a job lost on every run never ends.
  `TestReschedule_BudgetEndsItLostAfterMaxAttempts` is L11's test.

reschedule.qnt gains one constant, `budget`, true in every existing instance, so the properties of
S23 and L11 that read it keep their meaning and results. The requirements' text is unchanged.

# No VM is deleted under a job, by any path

Three fixes in a row (#325, #329, #331) each closed one way of deleting or replacing a VM while it
held a job: a changed spec, then the other reconciler triggers, then the pending allocation. The
rule they share was never written down once, so each new delete path, and each new state of an
allocation, could slip past it.

F7 states it once, over the resource: no VM is deleted while an allocation on it is pending or
running, except for named exceptions. `fleet.qnt` gains `vmDelete`, which models every delete
trigger and the allocation states pending, running and stopping; `vmDeleteFixed` holds, and
`vmDeletePendingIdle` (#331) and one `vmDeleteNoGuard*` instance per trigger, each with that
trigger's busy check removed, fail.

In the code, every delete goes through `fleet.RemoveVM`, which refuses a VM its busy view does not
show idle unless an exception is named; golangci-lint (forbidigo) refuses any other call to an
Orchard client's DeleteVM. Contract tests run the busy detection over real-shaped Nomad and Orchard
JSON, including the field #325 read and Nomad never sends. A tripwire logs an error and lists a
fleet problem when a VM taken for idle is deleted while Nomad still reports a job on it.

F6 keeps its statement and gains the model as its formal link.

L7 and L10 keep their statements, links and results; their model file changed only because it gained
`vmDelete`.

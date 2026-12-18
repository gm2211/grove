# Strict jobs: plan

Status: step 1 is built. #278, #281 and #283 shipped as v0.1.107, stopped every job Argos sends, and
were taken out in #295. This is how what they add comes back.

## What went wrong

They replaced how jobs run in one step: no network, no credentials, no readable output, and the old
way removed. An agent needs all three. Nothing tried them on one Mac, and nothing could go back.

## What they add, and why it is worth having

- **#278, sealed jobs.** Each job gets a new VM that is deleted afterwards, with no network, no host
  files and no credentials. A bad dependency can neither call out nor leave anything for the next job.
- **#281, proofs.** Lean proofs and tests tying the Go code to them, for who may run a job, using a VM
  once, masking credentials, and the firewall.
- **#283, actions bound to one VM.** grove runs a command in, or deletes, exactly the VM it means, not a
  newer one of the same name. It also sealed all job output.

## The rule

Strict by default: a job gets nothing it has not declared.

- **Sites:** the base list (`internal/broker/sites.go`) plus the ones the job declares. The worker's
  broker enforces it, outside the job's VM, and the VM's own firewall lets nothing else out.
- **Credentials:** placeholders only, as today, for the hosts of their kind.
- **Host files:** none, except the read-only Xcode share for a job that asks for it.
- **Output:** readable by whoever may read the job, with credentials masked. A job can ask for sealed
  output.
- The worker checks this from its own files, so a control plane that was taken over can't loosen it.

An agent that may reach GitHub can still send something to GitHub. The list narrows where data can
go; it does not seal the job. Only a job that declares no site is sealed.

## Steps

Each is its own release, goes to one Mac first, and must accept the jobs in
`internal/cli/live_jobs_test.go`.

1. **Record.** Brokers record the sites jobs reach beyond the base list, and refuse nothing. An
   operator sees them in `GET /fleet` (`grove.otherSites` of each worker).
2. **Declare.** Jobs can declare sites. Argos declares what step 1 showed it needs. grove reports jobs
   that reach more than they declared, and still refuses nothing.
3. **Enforce, per pool.** A pool with `jobs: strict` refuses the rest. New fleets start strict; ours
   switches once step 2 has reported nothing for a week.
4. **Bind actions to one VM** (#283), for sealed pools first.
5. **A new VM per job** (#278) for jobs that ask for it, and for every job that declares no site.
6. **Strict everywhere,** and the old way removed.

The proofs (#281) return with the step each one is about.

## What step 1 cannot see

Programs that ignore the proxy settings reach the internet directly, past the broker. Step 2 needs the
VM's firewall to count those, or step 3 would break them without warning.

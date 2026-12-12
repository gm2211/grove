import type { ReactNode } from "react";
import { Link } from "react-router";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { api } from "../api/client";
import type { ControlPlaneTailscale, GroveReport, Job, TailscaleReport, WorkerGrove, WorkerTailscale } from "../api/types";
import { TONES, toneOf, type Tone } from "./StatusPill";
import { ConfirmButton } from "./ConfirmButton";
import { LogLines, useJobLog } from "./LogViewer";
import { isTerminal, workerStatus, type FleetModel, type VMView, type WorkerView } from "../lib/fleetModel";
import { formatClock, formatJobDuration, formatRelativeAge, formatShort, shortRepo } from "../lib/format";
import type { Selection } from "../pages/Map";

/** The right-hand column: whatever is selected, what it is doing, and what you can do to it. */
export function MapDetail({ model, sel }: { model: FleetModel; sel: Selection }) {
  if (sel.job) return <JobDetail job={sel.job} vm={sel.vm} />;
  if (sel.vm && sel.worker) return <VMDetail v={sel.vm} worker={sel.worker} cp={model.controlPlane} />;
  if (sel.worker) return <WorkerDetail w={sel.worker} cp={model.controlPlane} />;
  return <Nothing model={model} />;
}

function usePrincipal() {
  return useQuery({ queryKey: ["whoami"], queryFn: api.whoAmI, staleTime: 60_000 }).data;
}

function Head({ kind, state, tone, name, what }: { kind: string; state: string; tone: Tone; name: string; what: ReactNode }) {
  const t = TONES[tone];
  return (
    <>
      <div className="flex items-baseline gap-[9px]">
        <span className="kicker" style={{ fontSize: 10 }}>
          {kind}
        </span>
        <span className="chip" style={{ borderColor: t.line, color: t.text, background: t.wash }}>
          {state}
        </span>
      </div>
      <span className="mono text-[14px] break-all text-[#eaf4f4]">{name}</span>
      <span className="text-[13px] leading-[1.6] text-[#9fb0b5]">{what}</span>
    </>
  );
}

function Facts({ rows }: { rows: [string, ReactNode][] }) {
  return (
    <div className="facts">
      {rows.map(([k, v]) => (
        <div key={k} className="fact">
          <span className="k">{k}</span>
          <span className="v">{v}</span>
        </div>
      ))}
    </div>
  );
}

interface StageRow {
  name: string;
  tone: Tone | "off";
  what?: string;
  note?: string;
  live?: boolean;
}

function Stages({ label, rows }: { label: string; rows: StageRow[] }) {
  return (
    <div className="flex flex-col gap-2">
      <span className="kicker" style={{ fontSize: 10 }}>
        {label}
      </span>
      <div className="stages">
        {rows.map((s, i) => {
          const off = s.tone === "off";
          const dot = off ? "#383f46" : TONES[s.tone as Tone].dot;
          return (
            <div key={i} className="stage">
              <span className="spine">
                <span className={s.live ? "dot live" : ""} style={{ background: dot }} />
              </span>
              <span className="flex min-w-0 flex-col gap-0.5">
                <span className="name" style={{ color: off ? "#77838a" : s.live ? "var(--accent)" : "#c3d1d5" }}>
                  {s.name}
                </span>
                {s.what && <span className="what">{s.what}</span>}
              </span>
              <span className="note">{s.note ?? ""}</span>
            </div>
          );
        })}
      </div>
    </div>
  );
}

function WorkerDetail({ w, cp }: { w: WorkerView; cp?: GroveReport }) {
  const qc = useQueryClient();
  const principal = usePrincipal();
  const operator = principal?.scopes.includes("operator") ?? false;
  // The holder of worker:snooze:<name> may snooze and wake this worker, like an operator.
  const canSnooze = operator || (principal?.scopes.includes(`worker:snooze:${w.name}`) ?? false);
  const invalidate = () => qc.invalidateQueries({ queryKey: ["fleet"] });
  const pause = useMutation({ mutationFn: () => api.pauseWorker(w.name), onSuccess: invalidate });
  const resume = useMutation({ mutationFn: () => api.resumeWorker(w.name), onSuccess: invalidate });
  const snooze = useMutation({ mutationFn: () => api.snoozeWorker(w.name, "2h"), onSuccess: invalidate });
  const wake = useMutation({ mutationFn: () => api.wakeWorker(w.name), onSuccess: invalidate });

  const status = workerStatus(w);
  const e = w.worker;
  const reasons = e?.pauseReasons ?? [];
  const what = {
    online: `Taking work. ${w.used} of ${w.slots} VM slots in use, ${w.running} job${w.running === 1 ? "" : "s"} running across its VMs.`,
    paused: `Paused: Orchard places no new VMs here${reasons.length ? ` (${reasons.join(", ")})` : ""}. Running VMs keep their jobs.`,
    snoozed: `Snoozed until ${formatClock(e?.snoozedUntil)}${e?.snoozeMode === "now" ? ", jobs moved off" : ", running jobs finish first"}. Queued jobs wait for another Mac or for the snooze to end.`,
    offline: "Not checking in with Orchard. Its VMs can't take jobs until it is back.",
    unknown: "Orchard doesn't list this Mac, but VMs still name it as their host.",
  }[status];

  const busy = pause.isPending || resume.isPending || snooze.isPending || wake.isPending;
  const err = pause.error ?? resume.error ?? snooze.error ?? wake.error;

  return (
    <div className="detail">
      <Head kind="Worker" state={status} tone={toneOf(status)} name={w.name} what={what} />
      <Stages
        label="VMs on this Mac"
        rows={
          w.vms.length
            ? w.vms.map((v) => ({
                name: v.vm.name,
                tone: toneOf(v.vm.status),
                live: v.running.length > 0,
                note: v.running.length ? `${v.running.length} running` : "idle",
              }))
            : [{ name: "no VMs yet", tone: "off" as const, note: "" }]
        }
      />
      <Facts
        rows={[
          ["arch", e?.arch ?? "—"],
          ["cores", e?.capacity?.cpu ?? "—"],
          ["memory", e?.capacity?.memoryMiB ? `${Math.round(e.capacity.memoryMiB / 1024)} GB` : "—"],
          ["vm slots", `${w.used} of ${w.slots}`],
          ["paused for", reasons.length ? reasons.join(", ") : "—"],
          ...(e?.snoozedUntil ? ([["snoozed till", `${formatClock(e.snoozedUntil)} · ${e.snoozeMode ?? "drain"}`]] as [string, string][]) : []),
        ]}
      />
      <div className="flex flex-wrap gap-2">
        {status === "snoozed" && canSnooze && (
          <button className="act act-rec" disabled={busy} onClick={() => wake.mutate()}>
            {wake.isPending ? "waking…" : "Wake"}
          </button>
        )}
        {status !== "snoozed" && operator && e && (e.cordoned ? (
          <button className="act act-rec" disabled={busy} onClick={() => resume.mutate()}>
            {resume.isPending ? "resuming…" : "Resume worker"}
          </button>
        ) : (
          <button className="act" disabled={busy} onClick={() => pause.mutate()}>
            {pause.isPending ? "pausing…" : "Pause worker"}
          </button>
        ))}
        {status === "online" && canSnooze && (
          <button className="act" disabled={busy} onClick={() => snooze.mutate()}>
            {snooze.isPending ? "snoozing…" : "Snooze 2h"}
          </button>
        )}
      </div>
      <WorkerGrove w={w} cp={cp} operator={operator} />
      <WorkerTailscaleBox w={w} operator={operator} />
      {err && <span className="mono text-[11px] text-[#eda3a3]">{String(err)}</span>}
    </div>
  );
}

/** The worker's grove version, and an operator's button to update it from here (no SSH). */
function WorkerGrove({ w, cp, operator }: { w: WorkerView; cp?: GroveReport; operator: boolean }) {
  const qc = useQueryClient();
  const update = useMutation({ mutationFn: () => api.updateWorker(w.name), onSuccess: () => qc.invalidateQueries({ queryKey: ["fleet"] }) });
  if (!w.worker) return null;
  const grove = w.worker.grove;
  const behind = !!grove?.version && !!cp?.version && olderVersion(grove.version, cp.version);
  const canUpdate = operator && grove?.updateMode !== "dev" && grove?.updateMode !== "unwritable";
  return (
    <div className="flex flex-col gap-2">
      <Facts rows={[[`grove on ${w.name}`, groveFact(grove, behind)]]} />
      {canUpdate && (
        <div className="flex flex-wrap gap-2">
          <button className={behind ? "act act-rec" : "act"} disabled={update.isPending || grove?.updateRequested} onClick={() => update.mutate()}>
            {update.isPending ? "asking…" : grove?.updateRequested ? "Update asked" : "Update grove"}
          </button>
        </div>
      )}
      {grove?.updateRequested && (
        <span className="text-[12px] leading-[1.6] text-[#9fb0b5]">
          {w.name} installs the latest verified release on its next poll, once no job is running there, then restarts.
        </span>
      )}
      {grove?.updateMode === "homebrew" && !grove.updateRequested && (
        <span className="text-[12px] leading-[1.6] text-[#9fb0b5]">
          {w.name} runs Homebrew's grove, so it doesn't update by itself. Update grove installs a verified copy its worker user owns
          and switches the worker to it; after that it keeps itself current.
        </span>
      )}
      {update.error && <span className="mono text-[11px] text-[#eda3a3]">{String(update.error)}</span>}
    </div>
  );
}

/** The worker's Mac's Tailscale, and an operator's button to update it from here. */
function WorkerTailscaleBox({ w, operator }: { w: WorkerView; operator: boolean }) {
  const qc = useQueryClient();
  const update = useMutation({
    mutationFn: () => api.updateWorkerTailscale(w.name),
    onSuccess: () => qc.invalidateQueries({ queryKey: ["fleet"] }),
  });
  const ts = w.worker?.tailscale;
  if (!w.worker || !ts) return null;
  const canUpdate = operator && !ts.updateBlocked;
  return (
    <div className="flex flex-col gap-2">
      <Facts rows={[[`tailscale on ${w.name}`, tailscaleFact(ts)]]} />
      {canUpdate && (
        <div className="flex flex-wrap gap-2">
          <button
            className={ts.updateAvailable ? "act act-rec" : "act"}
            disabled={update.isPending || ts.updateRequested || ts.updateState === "updating"}
            onClick={() => update.mutate()}
          >
            {update.isPending ? "asking…" : ts.updateRequested ? "Tailscale update asked" : "Update Tailscale"}
          </button>
        </div>
      )}
      {ts.updateRequested && (
        <span className="text-[12px] leading-[1.6] text-[#9fb0b5]">
          Once no job runs on {w.name}, its root helper installs Tailscale {ts.latest ?? "'s latest release"} and restarts tailscaled.
          The Mac drops off the tailnet for a moment and comes back by itself.
        </span>
      )}
      {operator && ts.updateBlocked && (
        <span className="text-[12px] leading-[1.6] text-[#9fb0b5]">Can't update from here: {ts.updateBlocked}</span>
      )}
      {update.data && !update.data.requested && update.data.note && (
        <span className="text-[12px] leading-[1.6] text-[#9fb0b5]">{update.data.note}</span>
      )}
      {update.error && <span className="mono text-[11px] text-[#eda3a3]">{String(update.error)}</span>}
    </div>
  );
}

const TAILSCALE_VARIANTS: Record<string, string> = {
  standalone: "standalone app",
  appstore: "App Store",
  homebrew: "Homebrew",
  linux: "Linux",
};

/** One line: the running version, the latest, the variant, and what its update is doing. */
export function tailscaleFact(t: TailscaleReport | WorkerTailscale | ControlPlaneTailscale | undefined): string {
  if (!t?.version) return t?.variant === undefined ? "not reported" : "not running";
  const wt = t as WorkerTailscale;
  const notes: string[] = [];
  if (wt.updateRequested && t.updateState === "waiting-for-jobs") notes.push("update waits for its jobs");
  else if (wt.updateRequested) notes.push("update asked");
  else if (t.updateState === "updating") notes.push("updating");
  else if (t.updateState === "failed") notes.push(t.updateError ? `update failed: ${t.updateError}` : "update failed");
  else if (t.latest && olderVersion(t.version, t.latest)) notes.push(`${t.latest} available`);
  else if (t.latest) notes.push("latest");
  if (t.installed) notes.push(`${t.installed} installed, not running yet`);
  if (t.variant) notes.push(TAILSCALE_VARIANTS[t.variant] ?? t.variant);
  if (t.autoUpdate === "on") notes.push("auto-update on");
  if (t.backendState && t.backendState !== "Running") notes.push(t.backendState);
  return [t.version, ...notes].join(" · ");
}

function VMDetail({ v, worker, cp }: { v: VMView; worker: WorkerView; cp?: GroveReport }) {
  const qc = useQueryClient();
  const principal = usePrincipal();
  const operator = principal?.scopes.includes("operator") ?? false;
  const recycle = useMutation({
    mutationFn: () => api.recycleVM(v.vm.name),
    onSuccess: () => qc.invalidateQueries({ queryKey: ["fleet"] }),
  });
  const raw = (v.vm.raw ?? {}) as Record<string, unknown>;
  const nodeReady = v.node?.status === "ready";
  const ttlLeft = v.ttlLeftMs !== undefined ? formatShort(v.ttlLeftMs) : undefined;
  const what = [
    `A ${v.vm.pool ?? "?"} VM on ${worker.name}.`,
    v.node ? `Its Nomad node is ${v.node.status}${v.running.length ? ` and running ${v.running.length} job${v.running.length === 1 ? "" : "s"}` : ""}.` : "Its Nomad node hasn't registered yet.",
    ttlLeft ? `grove replaces it in ${ttlLeft}, when its TTL runs out.` : "",
  ].join(" ");

  return (
    <div className="detail">
      <Head kind="VM" state={v.vm.status} tone={toneOf(v.vm.status)} name={v.vm.name} what={what} />
      <Stages
        label="VM lifecycle"
        rows={[
          { name: "created by orchard", tone: "teal", what: "Tart clone of the pool's image.", note: v.createdAt ? formatRelativeAge(new Date(v.createdAt).toISOString()) : "" },
          { name: "nomad node joins", tone: v.node ? toneOf(v.node.status) : "off", what: "Enrolled with its own mTLS cert and pool.", note: v.node?.status ?? "waiting" },
          { name: "running jobs", tone: v.running.length ? "teal" : nodeReady ? "grey" : "off", live: v.running.length > 0, what: "Nomad packs this pool's jobs in.", note: `${v.running.length} now · ${v.jobs.length} total` },
          { name: "drain & recycle", tone: "off", what: "Drained, deleted, replaced from fleet.yaml.", note: ttlLeft ? `in ${ttlLeft}` : "no ttl" },
        ]}
      />
      <Facts
        rows={[
          ["worker", worker.name],
          ["pool", v.vm.pool ?? "—"],
          ["image", typeof raw.image === "string" ? raw.image : "—"],
          ["size", `${v.vm.capacity?.cpu ?? "?"} vCPU · ${v.vm.capacity?.memoryMiB ? Math.round(v.vm.capacity.memoryMiB / 1024) : "?"} GB`],
          ["node", v.node ? `${v.node.name} · ${v.node.status}` : "—"],
          ["restarts", typeof raw.restartCount === "number" ? raw.restartCount : "—"],
        ]}
      />
      {operator && (
        <div className="flex flex-wrap gap-2">
          <ConfirmButton
            label={recycle.isPending ? "recycling…" : "Recycle VM"}
            confirmLabel="sure? recycle"
            disabled={recycle.isPending}
            onConfirm={() => recycle.mutate()}
          />
        </div>
      )}
      {recycle.error && <span className="mono text-[11px] text-[#eda3a3]">{String(recycle.error)}</span>}
      <WorkerGrove w={worker} cp={cp} operator={operator} />
      <WorkerTailscaleBox w={worker} operator={operator} />
    </div>
  );
}

function JobDetail({ job, vm }: { job: Job; vm?: VMView }) {
  const qc = useQueryClient();
  const principal = usePrincipal();
  const canCancel = principal?.scopes.includes("operator") || job.request.submittedBy === principal?.id;
  const cancel = useMutation({
    mutationFn: () => api.cancelJob(job.id),
    onSuccess: () => {
      qc.invalidateQueries({ queryKey: ["jobs"] });
      qc.invalidateQueries({ queryKey: ["job", job.id] });
    },
  });
  const terminal = isTerminal(job.status);
  const showLog = job.status === "running";
  const { lines } = useJobLog(job.id, job.status, showLog);
  const tail = lines.slice(-6);

  const where = job.node ?? vm?.vm.name;
  const what =
    job.status === "pending"
      ? job.pendingReason ?? `Waiting for a free slot in the ${job.request.pool} pool.`
      : job.status === "running"
        ? `${job.request.kind} job running on ${where ?? "a VM"} for ${formatJobDuration(job.startedAt, null)}.`
        : job.quarantined
          ? `Quarantined: ${job.failureReason ?? "lost on two different machines"}.`
          : job.failureReason ?? `${job.status} after ${formatJobDuration(job.startedAt, job.finishedAt)}${job.exitCode != null ? `, exit ${job.exitCode}` : ""}.`;

  const finishedTone: Tone | "off" = terminal ? toneOf(job.status) : "off";
  const attempts = job.attempts ?? [];

  return (
    <div className="detail">
      <Head kind="Job" state={job.status} tone={toneOf(job.status)} name={job.id} what={what} />
      <Stages
        label="Job lifecycle"
        rows={[
          { name: "submitted", tone: "teal", what: `by ${job.request.requester ?? "—"}`, note: formatRelativeAge(job.submittedAt) },
          { name: "placed", tone: job.node ? "teal" : job.status === "pending" ? "blue" : "off", live: job.status === "pending", what: job.node ? `on ${job.node}` : "Nomad is looking for room", note: job.node ? "" : "waiting" },
          ...attempts.slice(0, -1).map((a, i) => ({
            name: `attempt ${i + 1} · ${a.outcome}`,
            tone: toneOf(a.outcome === "exited" ? "failed" : a.outcome) as Tone,
            what: a.reason ?? `on ${a.vm}`,
            note: a.finishedAt ? formatRelativeAge(a.finishedAt) : "",
          })),
          { name: "running", tone: job.startedAt ? "teal" : "off", live: job.status === "running", what: shortRepo(job.request.repo) ? `${shortRepo(job.request.repo)}@${job.request.ref ?? "HEAD"}` : job.request.script.split("\n")[0], note: job.startedAt ? formatJobDuration(job.startedAt, job.finishedAt) : "" },
          { name: terminal ? job.status : "finished", tone: finishedTone, what: terminal && job.exitCode != null ? `exit ${job.exitCode}` : undefined, note: job.finishedAt ? formatRelativeAge(job.finishedAt) : "" },
        ]}
      />
      {showLog && (
        <div className="logpane tail">
          <div className="logpane-head">
            <span className="dot live" style={{ background: "var(--accent)" }} />
            <span className="kicker" style={{ fontSize: 10 }}>
              live log
            </span>
            <span className="mono text-[10px] text-[#46545a]">{lines.length} lines</span>
            <Link to={`/jobs/${encodeURIComponent(job.id)}`} className="mono ml-auto text-[10px] tracking-[0.08em]">
              FULL LOG ▸
            </Link>
          </div>
          <div className="py-1.5">
            <LogLines lines={tail} empty="connecting…" />
          </div>
        </div>
      )}
      <Facts
        rows={[
          ["kind", job.request.kind],
          ["pool", job.request.pool],
          ["repo", job.request.repo ? shortRepo(job.request.repo) : "—"],
          ["ref", job.request.ref ?? "—"],
          ["timeout", job.request.timeout ?? "—"],
        ]}
      />
      <div className="flex flex-wrap gap-2">
        <Link to={`/jobs/${encodeURIComponent(job.id)}`} className="act act-rec">
          Open job
        </Link>
        {!terminal && canCancel && (
          <ConfirmButton
            label={cancel.isPending ? "canceling…" : "Cancel"}
            confirmLabel="sure? cancel"
            disabled={cancel.isPending}
            onConfirm={() => cancel.mutate()}
          />
        )}
      </div>
    </div>
  );
}

/** a < b, for release versions "X.Y.Z" (a leading "v" ignored). Anything else is never older. */
export function olderVersion(a: string, b: string): boolean {
  const parse = (v: string) => {
    const m = /^v?(\d+)\.(\d+)\.(\d+)$/.exec(v.trim());
    return m ? [Number(m[1]), Number(m[2]), Number(m[3])] : undefined;
  };
  const x = parse(a);
  const y = parse(b);
  if (!x || !y) return false;
  for (let i = 0; i < 3; i++) if (x[i] !== y[i]) return x[i] < y[i];
  return false;
}

/** One line: the version, whether it trails the control plane, and what its update is doing. */
export function groveFact(g: GroveReport | WorkerGrove | undefined, behind = false): string {
  if (!g?.version) return (g as WorkerGrove | undefined)?.updateRequested ? "not reported · update asked" : "not reported";
  const notes: string[] = [];
  const wg = g as WorkerGrove;
  if (wg.updateRequested && g.updateState === "waiting-for-jobs") notes.push("update waits for its jobs");
  else if (wg.updateRequested) notes.push("update asked");
  else if (g.updateState === "updating") notes.push("updating");
  else if (g.updateState === "restarting") notes.push("restarting onto update");
  else if (g.updateState === "failed") notes.push(g.updateError ? `update failed: ${g.updateError}` : "update failed");
  else if (behind) notes.push("behind the control plane");
  if (g.updateMode === "homebrew") notes.push("Homebrew");
  if (g.updateMode === "manual") notes.push("auto-update off");
  return [g.version, ...notes].join(" · ");
}

function Nothing({ model }: { model: FleetModel }) {
  const qc = useQueryClient();
  const principal = usePrincipal();
  const operator = principal?.scopes.includes("operator") ?? false;
  const updateAll = useMutation({ mutationFn: api.updateFleet, onSuccess: () => qc.invalidateQueries({ queryKey: ["fleet"] }) });
  const updateTailscale = useMutation({
    mutationFn: api.updateFleetTailscale,
    onSuccess: () => qc.invalidateQueries({ queryKey: ["fleet"] }),
  });
  const cp = model.controlPlane;
  const cpTs = model.controlPlaneTailscale;
  const tsBehind = model.workers.filter((w) => w.worker?.tailscale?.updateAvailable).length +
    (cpTs?.updateAvailable && !cpTs.sameMachineAs ? 1 : 0);
  const tsBlocked = model.workers.filter((w) => w.worker?.tailscale?.updateBlocked);
  const behind = cp?.version
    ? model.workers.filter((w) => w.worker?.grove?.version && olderVersion(w.worker.grove.version, cp.version!)).length
    : 0;
  const online = model.workers.filter((w) => workerStatus(w) === "online").length;
  const slots = model.workers.reduce((n, w) => n + w.slots, 0);
  const used = model.workers.reduce((n, w) => n + w.used, 0);
  return (
    <div className="detail">
      <span className="kicker" style={{ fontSize: 10 }}>
        Nothing selected
      </span>
      <span className="mono text-[14px] text-[#eaf4f4]">—</span>
      <span className="text-[13px] leading-[1.6] text-[#9fb0b5]">
        Select a worker to see its VMs, a VM to see the jobs Nomad packed into it, or a queued job to see why it is waiting.
      </span>
      <Facts
        rows={[
          ["workers", `${online} of ${model.workers.length} taking work`],
          ["vm slots", `${used} of ${slots} in use`],
          ["running", model.runningJobs],
          ["queued", model.queue.length],
          ["grove", cp ? groveFact(cp) : "—"],
          ...(cpTs
            ? ([["tailscale", cpTs.sameMachineAs ? `${tailscaleFact(cpTs)} · on ${cpTs.sameMachineAs}'s Mac` : tailscaleFact(cpTs)]] as [string, string][])
            : []),
          ...(tsBehind ? ([["tailscale behind", `${tsBehind} machine${tsBehind === 1 ? "" : "s"}`]] as [string, string][]) : []),
          ...(behind ? ([["behind", `${behind} worker${behind === 1 ? "" : "s"} on an older grove`]] as [string, string][]) : []),
        ]}
      />
      {operator && (
        <div className="flex flex-wrap gap-2">
          <button className={behind ? "act act-rec" : "act"} disabled={updateAll.isPending} onClick={() => updateAll.mutate()}>
            {updateAll.isPending ? "asking…" : "Update grove everywhere"}
          </button>
          <button className={tsBehind ? "act act-rec" : "act"} disabled={updateTailscale.isPending} onClick={() => updateTailscale.mutate()}>
            {updateTailscale.isPending ? "asking…" : "Update Tailscale everywhere"}
          </button>
        </div>
      )}
      {updateAll.isSuccess && (
        <span className="text-[12px] leading-[1.6] text-[#9fb0b5]">
          Asked every Mac and the control plane. Each installs the latest verified release once no job is running on it.
        </span>
      )}
      {updateAll.error && <span className="mono text-[11px] text-[#eda3a3]">{String(updateAll.error)}</span>}
      {updateTailscale.data && (
        <span className="text-[12px] leading-[1.6] text-[#9fb0b5]">
          Asked {updateTailscale.data.workers.filter((r) => r.requested).length} of {updateTailscale.data.workers.length} Macs
          {updateTailscale.data.controlPlane ? " and the control plane" : ""}. Each installs the latest Tailscale once no job runs on it.
          {updateTailscale.data.controlPlaneNote ? ` Control plane: ${updateTailscale.data.controlPlaneNote}.` : ""}
        </span>
      )}
      {operator && tsBlocked.length > 0 && (
        <span className="text-[12px] leading-[1.6] text-[#9fb0b5]">
          {tsBlocked.map((w) => `${w.name}: ${w.worker!.tailscale!.updateBlocked}`).join(" · ")}
        </span>
      )}
      {updateTailscale.error && <span className="mono text-[11px] text-[#eda3a3]">{String(updateTailscale.error)}</span>}
    </div>
  );
}

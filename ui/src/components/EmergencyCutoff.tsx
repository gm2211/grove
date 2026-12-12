import { useState } from "react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { api, ApiError } from "../api/client";
import type { CutoffReport } from "../api/types";
import { Button } from "./Button";
import { StatusPill } from "./StatusPill";

/**
 * The emergency kill switch (POST /api/v1/emergency/cutoff, `grove cutoff`).
 *
 * It revokes every node's credentials, cancels every job, deletes every VM and pauses every
 * worker; a machine comes back only by running `grove setup` on it and having its join approved.
 * So the button stays disabled until the operator types the confirmation text, and there is no
 * undo here, by design.
 */
export function EmergencyCutoff({ allowed }: { allowed: boolean }) {
  const queryClient = useQueryClient();
  const status = useQuery({ queryKey: ["cutoff"], queryFn: api.getCutoff, retry: false, refetchInterval: 15_000, enabled: allowed });
  const [typed, setTyped] = useState("");
  const [reason, setReason] = useState("");
  const [report, setReport] = useState<CutoffReport | null>(null);

  const engage = useMutation({
    mutationFn: () => api.engageCutoff(reason.trim()),
    onSuccess: (next) => {
      setTyped("");
      setReport(next);
      void queryClient.invalidateQueries();
    },
  });

  if (!allowed) return null;
  if (status.error instanceof ApiError && status.error.status === 503) return null;

  const confirm = status.data?.confirm ?? "CUT OFF";
  const engaged = status.data?.engaged ?? false;
  const everEngaged = status.data && !status.data.engagedAt.startsWith("0001-");
  const workers = status.data?.workers ?? [];

  return (
    <section className="panel flex flex-col gap-4 p-5 lg:col-span-2" style={{ borderColor: "var(--red-text)" }}>
      <div className="panel-head">
        <span className="kicker" style={{ fontSize: 10, color: "var(--red-text)" }}>
          Emergency cutoff
        </span>
        {status.data && <StatusPill status={engaged ? "failed" : "exited"} label={engaged ? "in force" : "off"} />}
      </div>
      <p className="m-0 text-[13px] leading-[1.6] text-[#9fb0b5]">
        Cuts every node off from grove at once: every worker's and client Mac's credentials are revoked, every job is
        cancelled, every VM is deleted and every worker is paused. Nothing reconnects by itself. Each machine comes back
        only by running <code className="mono">grove setup</code> on it and approving its join here.
      </p>

      {everEngaged && status.data && (
        <div className="facts">
          <div className="fact">
            <span className="k">engaged</span>
            <span className="v">
              {new Date(status.data.engagedAt).toLocaleString()}
              {status.data.by ? ` by ${status.data.by}` : ""}
              {status.data.reason ? ` (${status.data.reason})` : ""}
            </span>
          </div>
          {workers.map((w) => (
            <div key={w.name} className="fact">
              <span className="k">{w.name}</span>
              <span className="v" style={{ color: w.restoredAt ? "var(--accent)" : "var(--red-text)" }}>
                {w.restoredAt ? `back since ${new Date(w.restoredAt).toLocaleString()}` : "cut off: run grove setup on it"}
              </span>
            </div>
          ))}
        </div>
      )}

      <div className="flex gap-3">
        <label className="field flex-1">
          <span className="label">type {confirm} to arm</span>
          <input className="input" value={typed} onChange={(e) => setTyped(e.target.value)} placeholder={confirm} autoComplete="off" />
        </label>
        <label className="field flex-1">
          <span className="label">reason · optional</span>
          <input className="input" value={reason} onChange={(e) => setReason(e.target.value)} placeholder="what happened" />
        </label>
      </div>
      <div className="flex items-center gap-2">
        <Button variant="danger" disabled={typed.trim() !== confirm || engage.isPending} onClick={() => engage.mutate()}>
          {engage.isPending ? "Cutting off…" : "Cut every node off"}
        </Button>
      </div>
      {engage.error && <div className="mono text-[11.5px] text-[#eda3a3]">{String(engage.error)}</div>}
      {report && (
        <div className="mono text-[11.5px] leading-[1.6] text-[#c3d1d5]">
          revoked {report.revokedCredentials.length} credentials, ended {report.severedRequests} requests, cancelled{" "}
          {report.canceledJobs.length} jobs, deleted {report.deletedVMs.length} VMs, paused {report.pausedWorkers.length} workers.
          {(report.errors ?? []).map((e) => (
            <div key={e} className="text-[#eda3a3]">
              ! {e}
            </div>
          ))}
        </div>
      )}
    </section>
  );
}

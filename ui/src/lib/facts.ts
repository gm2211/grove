import type { ControlPlaneTailscale, GroveReport, TailscaleReport, WorkerGrove, WorkerTailscale } from "../api/types";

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

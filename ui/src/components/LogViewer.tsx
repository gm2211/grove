import type { LogLine } from "../api/client";

export const OUTPUT_DISABLED = "Logs and artifacts are disabled for untrusted builds.";

/** Never connect to or replay job output, including cached and historical output. */
export function useJobLog(_jobId: string, _jobStatus: string, _enabled = true) {
  return { lines: [] as LogLine[], connected: false };
}

export function LogLines(_props: { lines: LogLine[]; empty?: string }) {
  return <div className="mono px-3 py-2 text-[11px] text-[#a3b0b4]">{OUTPUT_DISABLED}</div>;
}

export function LogViewer(_props: { jobId: string; follow: boolean; jobStatus: string }) {
  return <div className="logpane"><LogLines lines={[]} /></div>;
}

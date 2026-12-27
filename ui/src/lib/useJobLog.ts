import { useEffect, useRef, useState } from "react";
import { streamJobLogs, type LogLine } from "../api/client";
import { isTerminal } from "./fleetModel";

interface LogState {
  key: string;
  lines: LogLine[];
  connected: boolean;
}

const emptyLog = (key: string): LogState => ({ key, lines: [], connected: false });

/** Streams a job's log while `enabled`, reconnecting until the job is terminal. */
export function useJobLog(jobId: string, jobStatus: string, enabled = true) {
  const key = `${enabled ? "on" : "off"}:${jobId}`;
  const [state, setState] = useState(() => emptyLog(key));
  // Start over as soon as the job or `enabled` changes, during render rather than in an effect.
  if (state.key !== key) setState(emptyLog(key));

  const statusRef = useRef(jobStatus);
  useEffect(() => {
    statusRef.current = jobStatus;
  }, [jobStatus]);

  useEffect(() => {
    if (!enabled) return;
    // Ignore anything a previous stream delivers after the state has moved on.
    const update = (change: (prev: LogState) => Partial<LogState>) =>
      setState((prev) => (prev.key === key ? { ...prev, ...change(prev) } : prev));
    return streamJobLogs(jobId, {
      onOpen: () => update(() => ({ connected: true })),
      onError: () => update(() => ({ connected: false })),
      onLine: (entry) => update((prev) => ({ lines: [...prev.lines, entry] })),
      isTerminal: () => isTerminal(statusRef.current),
    });
  }, [jobId, enabled, key]);

  return { lines: state.lines, connected: state.connected };
}

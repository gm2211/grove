import type { JobStatus } from "../api/types";
import { TONES, toneOf } from "../lib/tone";

/** The Argos `.chip`: mono, uppercase, coloured hairline. */
export function StatusPill({ status, label }: { status: JobStatus | string; label?: string }) {
  const t = TONES[toneOf(status)];
  return (
    <span className="chip" style={{ borderColor: t.line, color: t.text, background: t.wash }}>
      {label ?? status}
    </span>
  );
}

export function Dot({ ok }: { ok: boolean }) {
  return <span className={`dot ${ok ? "live" : ""}`} style={{ background: ok ? "var(--accent)" : "var(--red)" }} />;
}

/** Row-level state: a coloured dot + lowercase mono text. */
export function StateDot({ status }: { status: JobStatus | string }) {
  const t = TONES[toneOf(status)];
  return (
    <span className="mono inline-flex items-center gap-2 whitespace-nowrap text-[11.5px] lowercase" style={{ color: t.text }}>
      <span className={`dot ${status === "running" ? "live" : ""}`} style={{ background: t.dot }} />
      {status}
    </span>
  );
}

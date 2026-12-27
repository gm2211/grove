/**
 * One status → one tone, everywhere. Teal is healthy or working, blue is waiting, amber is
 * paused or gave up, red is broken, grey is nothing happening.
 */
export type Tone = "teal" | "blue" | "amber" | "red" | "grey";

const TONE_OF: Record<string, Tone> = {
  // jobs
  pending: "blue",
  running: "teal",
  success: "teal",
  failed: "red",
  canceled: "amber",
  lost: "amber",
  // workers
  online: "teal",
  ready: "teal",
  paused: "amber",
  overloaded: "amber",
  cordoned: "amber",
  snoozed: "amber",
  offline: "red",
  // VMs / nodes
  initializing: "blue",
  starting: "blue",
  down: "red",
  // job attempts
  exited: "grey",
  setup: "amber",
};

export const TONES: Record<Tone, { dot: string; text: string; line: string; wash: string }> = {
  teal: { dot: "var(--accent)", text: "var(--accent)", line: "var(--accent-line)", wash: "var(--accent-wash-2)" },
  blue: { dot: "var(--blue)", text: "var(--blue)", line: "var(--blue-line)", wash: "var(--blue-wash)" },
  amber: { dot: "var(--amber)", text: "var(--amber)", line: "var(--amber-line)", wash: "var(--amber-wash)" },
  red: { dot: "var(--red)", text: "var(--red-text)", line: "var(--red-line)", wash: "var(--red-wash)" },
  grey: { dot: "var(--grey)", text: "var(--fg-muted)", line: "var(--border-3)", wash: "transparent" },
};

export function toneOf(status: string | undefined): Tone {
  return TONE_OF[status ?? ""] ?? "grey";
}

export function statusColor(status: string): string {
  return TONES[toneOf(status)].dot;
}

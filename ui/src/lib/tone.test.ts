import { expect, test } from "vitest";
import { toneOf, type Tone } from "./tone";

test("U2 every job, worker and VM status maps to its documented tone", () => {
  const documented: Record<string, Tone> = {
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
  const actual = Object.fromEntries(Object.keys(documented).map((status) => [status, toneOf(status)]));
  expect(actual).toEqual(documented);
});

test("U2 an unknown or missing status is grey", () => {
  expect(toneOf("no-such-status")).toBe("grey");
  expect(toneOf("")).toBe("grey");
  expect(toneOf(undefined)).toBe("grey");
});

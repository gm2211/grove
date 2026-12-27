import { afterEach, expect, test, vi } from "vitest";
import { msSince, msUntil } from "./format";

afterEach(() => {
  vi.useRealTimers();
});

test("U5 elapsed, waiting and expiry times are measured to the fetch time", () => {
  // The wall clock is far from the fetch time, so reading it would give a different answer.
  vi.useFakeTimers();
  vi.setSystemTime(new Date("2030-06-15T00:00:00Z"));
  const fetchedAt = Date.parse("2026-01-01T12:00:00Z");

  expect(msSince("2026-01-01T11:59:00Z", fetchedAt)).toBe(60_000);
  expect(msUntil("2026-01-01T12:05:00Z", fetchedAt)).toBe(300_000);
});

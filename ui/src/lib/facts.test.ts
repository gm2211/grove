import { expect, test } from "vitest";
import { groveFact, olderVersion, tailscaleFact } from "./facts";

test("U3 olderVersion compares release versions numerically", () => {
  expect(olderVersion("0.1.9", "0.1.10")).toBe(true);
  expect(olderVersion("0.1.10", "0.1.9")).toBe(false);
  expect(olderVersion("0.9.0", "0.10.0")).toBe(true);
  expect(olderVersion("9.0.0", "10.0.0")).toBe(true);
  expect(olderVersion("1.2.3", "1.2.3")).toBe(false);
  expect(olderVersion("v1.2.3", "1.2.4")).toBe(true);
  expect(olderVersion("1.2.3", "v1.2.4")).toBe(true);
  expect(olderVersion("v1.2.3", "1.2.3")).toBe(false);
  expect(olderVersion("dev", "1.0.0")).toBe(false);
  expect(olderVersion("1.0.0", "dev")).toBe(false);
  expect(olderVersion("1.0.0-rc1", "2.0.0")).toBe(false);
  expect(olderVersion("1.0", "2.0.0")).toBe(false);
});

test("U3 tailscaleFact names an available update and a failed one", () => {
  expect(tailscaleFact({ version: "1.80.0", latest: "1.82.0" })).toBe("1.80.0 · 1.82.0 available");
  expect(tailscaleFact({ version: "1.80.0", latest: "1.82.0", updateState: "failed", updateError: "disk full" })).toBe(
    "1.80.0 · update failed: disk full",
  );
  expect(tailscaleFact({ version: "1.80.0", latest: "1.82.0", updateState: "failed" })).toBe("1.80.0 · update failed");
});

test("U3 groveFact says a worker is behind the control plane", () => {
  expect(groveFact({ version: "0.1.9" }, true)).toBe("0.1.9 · behind the control plane");
  expect(groveFact({ version: "0.1.9" }, false)).toBe("0.1.9");
});

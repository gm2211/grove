// @ts-expect-error the UI tsconfig has no Node types; this test runs under Node (vitest)
import { execFileSync } from "node:child_process";
import { expect, test } from "vitest";

test("U1 the UI lint rules reject a second request or token reader and allow client.ts", () => {
  // scripts/lint-rules.mjs lints each bad fixture (must be reported) and good fixture (must be clean)
  // against eslint.config.js and exits non-zero when one behaves otherwise.
  const out: string = execFileSync("node", ["scripts/lint-rules.mjs"], { encoding: "utf8" });
  expect(out).toContain("lint rule fixtures behave");
}, 60_000);

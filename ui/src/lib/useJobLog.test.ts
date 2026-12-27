// @vitest-environment jsdom
import { act, cleanup, renderHook } from "@testing-library/react";
import { afterEach, expect, test, vi } from "vitest";
import { streamJobLogs, type LogLine } from "../api/client";
import { useJobLog } from "./useJobLog";

vi.mock("../api/client", () => ({ streamJobLogs: vi.fn(() => () => {}) }));

const stream = vi.mocked(streamJobLogs);
const entry = (line: string): LogLine => ({ offset: 0, ts: "2026-01-01T00:00:00Z", stream: "stdout", line });

afterEach(() => {
  cleanup();
  stream.mockClear();
});

test("U4 switching jobs clears the log and ignores lines from the previous stream", () => {
  const { result, rerender } = renderHook(({ id }) => useJobLog(id, "running"), { initialProps: { id: "job-a" } });
  const a = stream.mock.calls[0][1];
  act(() => a.onLine(entry("from a")));
  expect(result.current.lines.map((l) => l.line)).toEqual(["from a"]);

  rerender({ id: "job-b" });
  expect(result.current.lines).toEqual([]);
  expect(stream.mock.calls.map((c) => c[0])).toEqual(["job-a", "job-b"]);
  const b = stream.mock.calls[1][1];

  act(() => a.onLine(entry("late from a")));
  act(() => b.onLine(entry("from b")));
  expect(result.current.lines.map((l) => l.line)).toEqual(["from b"]);
});

test("U4 a disabled log opens no stream", () => {
  const { result } = renderHook(() => useJobLog("job-a", "running", false));
  expect(stream).not.toHaveBeenCalled();
  expect(result.current).toEqual({ lines: [], connected: false });
});

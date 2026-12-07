/** @vitest-environment happy-dom */
import { describe, it, expect, beforeEach, afterEach, vi } from "vitest";
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { MemoryRouter } from "react-router-dom";
import { Logs } from "./Logs";

// #393: after a reconnect each source's tail is replayed, so the aggregated
// view must drop that source's lines on "reset" or show them twice — in the
// view and in the downloaded .log.

type Frame = { type: string; subId: string; data?: unknown };
const handlers = vi.hoisted(() => new Map<string, (f: Frame) => void>());

vi.mock("../lib/live", () => ({
  ensureLive: () => {},
  live: {
    subscribeLogs: (subId: string, _id: string, _tail: string, h: (f: Frame) => void) => handlers.set(subId, h),
    unsubscribe: (subId: string) => handlers.delete(subId),
  },
}));
vi.mock("../lib/api", async (importOriginal) => {
  const actual = await importOriginal<typeof import("../lib/api")>();
  return {
    ...actual,
    api: {
      ...actual.api,
      containers: () => Promise.resolve([
        { id: "aaa", name: "web", image: "nginx", state: "running", status: "Up", networks: [], ports: [] },
        { id: "bbb", name: "db", image: "pg", state: "running", status: "Up", networks: [], ports: [] },
      ]),
      parseRules: () => Promise.resolve([]),
    },
  };
});

let container: HTMLDivElement;
let root: Root;

beforeEach(async () => {
  (globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
  localStorage.setItem("dc.logs.selected", JSON.stringify(["aaa", "bbb"]));
  vi.useFakeTimers({ shouldAdvanceTime: true });
  container = document.createElement("div");
  document.body.appendChild(container);
  root = createRoot(container);
  await act(async () => {
    root.render(<MemoryRouter><Logs /></MemoryRouter>);
  });
  await act(async () => {});
});
afterEach(() => {
  act(() => root.unmount());
  container.remove();
  vi.useRealTimers();
  localStorage.clear();
  handlers.clear();
});

const line = (subId: string, message: string, ts: string): Frame => ({ type: "log", subId, data: { stream: "stdout", timestamp: ts, message } });
const count = (text: string) => container.textContent!.split(text).length - 1;

describe("Logs on reconnect", () => {
  it("drops only the reset source's lines, so its replayed tail appears once", async () => {
    const web = handlers.get("glog:aaa")!;
    const db = handlers.get("glog:bbb")!;
    expect(web).toBeDefined();
    await act(async () => {
      web(line("glog:aaa", "web-line", "2026-01-01T00:00:01Z"));
      db(line("glog:bbb", "db-line", "2026-01-01T00:00:02Z"));
      vi.advanceTimersByTime(300);
    });
    expect(count("web-line")).toBe(1);

    await act(async () => {
      web({ type: "reset", subId: "glog:aaa" });
      web(line("glog:aaa", "web-line", "2026-01-01T00:00:01Z"));
      vi.advanceTimersByTime(300);
    });
    expect(count("web-line")).toBe(1);
    expect(count("db-line")).toBe(1); // the other source is untouched
  });
});

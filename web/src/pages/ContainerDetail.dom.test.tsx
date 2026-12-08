/** @vitest-environment happy-dom */
import { describe, it, expect, beforeEach, afterEach, vi } from "vitest";
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { MemoryRouter, Route, Routes } from "react-router-dom";
import { DialogProvider } from "../components/Dialog";
import { ContainerDetail } from "./ContainerDetail";

// #393: after a reconnect the socket re-sends the logs subscription with its
// tail, so the page must drop what it holds first or show every line twice.
// #391: a failed Start/Stop/Restart must say why.

type Frame = { type: string; subId: string; data?: unknown };
const handlers = vi.hoisted(() => new Map<string, (f: Frame) => void>());
const containerAction = vi.hoisted(() => vi.fn());

vi.mock("../lib/live", () => ({
  ensureLive: () => {},
  live: {
    subscribeStats: () => {},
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
      container: () => Promise.resolve({ id: "abc", name: "web", image: "nginx", state: "exited", status: "Exited", created: "2026-01-01T00:00:00Z", restartCount: 0, command: ["nginx"], env: [], mounts: [], ports: [], networks: [], labels: {} }),
      containerAction,
      containerHistory: () => Promise.resolve([]),
      metricsHistory: () => Promise.resolve({ samples: [] }),
    },
  };
});
vi.mock("../components/MetricsHistory", () => ({ MetricsHistory: () => null }));
vi.mock("../components/StatsChart", () => ({ StatsCharts: () => null }));
vi.mock("../components/NetworkStats", () => ({ NetworkStats: () => null }));
vi.mock("../auth/access", () => ({ useCanWrite: () => false }));

let container: HTMLDivElement;
let root: Root;

beforeEach(async () => {
  (globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
  vi.useFakeTimers({ shouldAdvanceTime: true });
  container = document.createElement("div");
  document.body.appendChild(container);
  root = createRoot(container);
  await act(async () => {
    root.render(
      <MemoryRouter initialEntries={["/containers/abc"]}>
        <DialogProvider>
          <Routes><Route path="/containers/:id" element={<ContainerDetail />} /></Routes>
        </DialogProvider>
      </MemoryRouter>,
    );
  });
});
afterEach(() => {
  act(() => root.unmount());
  container.remove();
  vi.useRealTimers();
  vi.clearAllMocks();
});

const line = (message: string): Frame => ({ type: "log", subId: "logs:abc", data: { stream: "stdout", timestamp: "2026-01-01T00:00:00Z", message } });
const count = (text: string) => container.textContent!.split(text).length - 1;

describe("ContainerDetail logs on reconnect", () => {
  it("drops the held lines on reset, so the re-sent tail appears once", async () => {
    const tab = [...container.querySelectorAll("button")].find((b) => b.textContent === "Logs")!;
    await act(async () => tab.click());
    const h = handlers.get("logs:abc")!;
    await act(async () => { h(line("hello-line")); vi.advanceTimersByTime(300); });
    expect(count("hello-line")).toBe(1);

    // Reconnect: reset, then the server replays the tail.
    await act(async () => { h({ type: "reset", subId: "logs:abc" }); h(line("hello-line")); vi.advanceTimersByTime(300); });
    expect(count("hello-line")).toBe(1);
  });
});

describe("ContainerDetail actions", () => {
  it("shows why a Start failed", async () => {
    containerAction.mockRejectedValueOnce(new Error("port is already allocated"));
    const start = [...container.querySelectorAll("button")].find((b) => b.textContent?.trim() === "Start")!;
    await act(async () => start.click());
    expect(container.textContent).toContain("Could not start the container");
    expect(container.textContent).toContain("port is already allocated");
  });
});

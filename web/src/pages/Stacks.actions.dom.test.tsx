/** @vitest-environment happy-dom */
import { describe, it, expect, beforeEach, afterEach, vi } from "vitest";
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { MemoryRouter } from "react-router-dom";
import { Stacks } from "./Stacks";
import { DialogProvider } from "../components/Dialog";
import { clearPrefs } from "../lib/prefs";
import type { Stack } from "../lib/types";

// A failed compose action answers 200 {ok:false, error}, and a busy stack 409.
// The page never read `ok`, so a failed Stop looked exactly like a successful
// one, and the 409 was an unhandled rejection (#391).

const stackAction = vi.hoisted(() => vi.fn());

vi.mock("../lib/api", () => ({
  api: {
    stacks: () => Promise.resolve([{ project: "web", configFile: "/srv/web/compose.yml", workingDir: "/srv/web", containers: [], running: 1 }] as Stack[]),
    projects: () => Promise.resolve({ projects: [] }),
    stackAction,
    hosts: () => Promise.resolve([]),
    savePrefs: () => Promise.resolve({ ok: true }),
  },
}));
vi.mock("../lib/dockerEvents", () => ({ useDockerEventTick: () => 0 }));

let container: HTMLDivElement;
let root: Root;

const titled = (t: string) => container.querySelector(`button[title="${t}"]`) as HTMLButtonElement;

beforeEach(async () => {
  (globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
  clearPrefs();
  container = document.createElement("div");
  document.body.appendChild(container);
  root = createRoot(container);
  await act(async () => {
    root.render(<MemoryRouter><DialogProvider><Stacks /></DialogProvider></MemoryRouter>);
  });
});
afterEach(() => { act(() => root.unmount()); container.remove(); vi.clearAllMocks(); });

describe("Stacks actions report failure", () => {
  it("shows the error of a 200 {ok:false} answer", async () => {
    stackAction.mockResolvedValue({ ok: false, error: "service db: container is marked for removal" });
    await act(async () => titled("Stop").click());
    expect(stackAction).toHaveBeenCalledWith("web", "stop");
    expect(container.textContent).toContain("Could not stop web");
    expect(container.textContent).toContain("container is marked for removal");
  });

  it("shows a rejected request (409 busy) instead of an unhandled rejection", async () => {
    stackAction.mockRejectedValue(new Error("another action is running on this stack"));
    await act(async () => titled("Restart").click());
    expect(container.textContent).toContain("Could not restart web");
    expect(container.textContent).toContain("another action is running");
  });

  it("stays quiet on success", async () => {
    stackAction.mockResolvedValue({ ok: true });
    await act(async () => titled("Stop").click());
    expect(container.textContent).not.toContain("Could not");
  });
});

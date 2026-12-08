/** @vitest-environment happy-dom */
import { describe, it, expect, beforeEach, afterEach, vi } from "vitest";
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { MemoryRouter } from "react-router-dom";
import { DialogProvider } from "../components/Dialog";
import { Projects } from "./Projects";

// The list row's Down button ran docker compose down with one click (#392).

const downProject = vi.hoisted(() => vi.fn());

vi.mock("../lib/api", async (importOriginal) => {
  const actual = await importOriginal<typeof import("../lib/api")>();
  return {
    ...actual,
    api: {
      ...actual.api,
      projects: () => Promise.resolve({ composeAvailable: true, projects: [{ id: 3, name: "shop", slug: "shop", composeFile: "compose.yml", hostId: 0 }] }),
      stacks: () => Promise.resolve([{ project: "shop", containers: [], running: 1 }]),
      hosts: () => Promise.resolve([]),
      backupJobs: () => Promise.resolve([]),
      downProject,
      savePrefs: () => Promise.resolve(),
    },
  };
});
vi.mock("../lib/dockerEvents", () => ({ useDockerEventTick: () => 0 }));

let container: HTMLDivElement;
let root: Root;

beforeEach(async () => {
  (globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
  container = document.createElement("div");
  document.body.appendChild(container);
  root = createRoot(container);
  await act(async () => {
    root.render(<MemoryRouter><DialogProvider><Projects /></DialogProvider></MemoryRouter>);
  });
});
afterEach(() => { act(() => root.unmount()); container.remove(); vi.clearAllMocks(); });

describe("Projects list Down", () => {
  it("asks first, and runs down only once confirmed", async () => {
    downProject.mockResolvedValue({ ok: true, output: "" });
    const down = container.querySelector('button[title="Down"]') as HTMLButtonElement;
    expect(down).not.toBeNull();
    await act(async () => down.click());
    expect(downProject).not.toHaveBeenCalled();
    expect(container.textContent).toContain('Take "shop" down?');
    const confirm = [...container.querySelectorAll("form button")].find((b) => b.textContent?.trim() === "Down") as HTMLButtonElement;
    await act(async () => confirm.click());
    expect(downProject).toHaveBeenCalledWith(3);
  });
});

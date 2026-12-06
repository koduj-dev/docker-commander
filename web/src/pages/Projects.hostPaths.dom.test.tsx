/** @vitest-environment happy-dom */
import { describe, it, expect, beforeEach, afterEach, vi } from "vitest";
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { MemoryRouter } from "react-router-dom";
import { DialogProvider } from "../components/Dialog";
import { Projects, hostPathsRefusal } from "./Projects";
import { ApiError } from "../lib/api";
import { resetAccessCache } from "../auth/access";

// Moving a project that allows host paths keeps the opt-in on the new host, and
// the server refuses that without Hosts write there (GHSA-j64h-39pj-r6jx). The
// refusal was a bare 403 message; the settings must say what to do — before
// the click when the account's access shows it, and on the 403 regardless.

const renameProject = vi.hoisted(() => vi.fn());
const myAccess = vi.hoisted(() => vi.fn());

vi.mock("../lib/api", async (importOriginal) => {
  const actual = await importOriginal<typeof import("../lib/api")>();
  return {
    ...actual,
    api: {
      ...actual.api,
      projects: () => Promise.resolve({ composeAvailable: true, projects: [{ id: 3, name: "shop", slug: "shop", composeFile: "compose.yml", hostId: 2, allowRemoteHostPaths: true }] }),
      stacks: () => Promise.resolve([]),
      hosts: () => Promise.resolve([{ id: 2, name: "staging", kind: "tcp", address: "" }, { id: 3, name: "prod", kind: "tcp", address: "" }]),
      backupJobs: () => Promise.resolve([]),
      renameProject,
      myAccess,
      savePrefs: () => Promise.resolve(),
    },
  };
});
vi.mock("../lib/dockerEvents", () => ({ useDockerEventTick: () => 0 }));
vi.mock("../auth/AuthContext", () => ({ useAuth: () => ({ user: { id: 9, username: "u", role: "user", readOnly: false } }) }));

let container: HTMLDivElement;
let root: Root;

const hostsWriteOn = (ids: number[]) => ({ admin: false, readOnly: false, roles: [], sections: null, effective: [{ section: "hosts", write: true, from: [], writeAllHosts: false, writeHosts: ids }] });

async function openSettingsAndPick(hostId: string) {
  await act(async () => {
    root.render(<MemoryRouter><DialogProvider><Projects /></DialogProvider></MemoryRouter>);
  });
  await act(async () => (container.querySelector('button[title="Settings (name, host)"]') as HTMLButtonElement).click());
  const select = [...container.querySelectorAll("select")].find((s) => s.closest("label")?.textContent?.includes("Deploy to host")) as HTMLSelectElement;
  await act(async () => {
    Object.getOwnPropertyDescriptor(HTMLSelectElement.prototype, "value")!.set!.call(select, hostId);
    select.dispatchEvent(new Event("change", { bubbles: true }));
  });
  await act(async () => {});
}

beforeEach(() => {
  (globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
  resetAccessCache();
  container = document.createElement("div");
  document.body.appendChild(container);
  root = createRoot(container);
});
afterEach(() => { act(() => root.unmount()); container.remove(); vi.clearAllMocks(); });

describe("Project settings: moving with host paths", () => {
  it("warns before saving when the account can't write Hosts on the target", async () => {
    myAccess.mockResolvedValue(hostsWriteOn([2]));
    await openSettingsAndPick("3");
    const note = container.querySelector('[role="note"]');
    expect(note?.textContent).toContain("Moving it to prod keeps that");
    expect(note?.textContent).toContain("Untick");
  });

  it("does not warn when the account can", async () => {
    myAccess.mockResolvedValue(hostsWriteOn([2, 3]));
    await openSettingsAndPick("3");
    expect(container.querySelector('[role="note"]')).toBeNull();
  });

  it("explains the 403 itself, for when access couldn't tell in advance", async () => {
    myAccess.mockRejectedValue(new Error("offline"));
    renameProject.mockRejectedValue(new ApiError(403, 'allowing host paths on a remote deploy requires write access to the "hosts" section'));
    await openSettingsAndPick("3");
    expect(container.querySelector('[role="note"]')).toBeNull(); // unknown access: no early warning
    const save = [...container.querySelectorAll("button")].find((b) => b.textContent?.trim() === "Save") as HTMLButtonElement;
    await act(async () => save.click());
    const confirm = [...container.querySelectorAll("form button")].find((b) => b.textContent?.includes("move")) as HTMLButtonElement | undefined;
    if (confirm) await act(async () => confirm.click());
    expect(container.textContent).toContain('Untick "Allow host paths" to move it');
  });

  it("drops the opt-in when moving to the local daemon instead of asking for Hosts write", async () => {
    myAccess.mockResolvedValue(hostsWriteOn([]));
    renameProject.mockResolvedValue({ ok: true });
    await openSettingsAndPick("0");
    expect(container.querySelector('[role="note"]')).toBeNull();
    const save = [...container.querySelectorAll("button")].find((b) => b.textContent?.trim() === "Save") as HTMLButtonElement;
    await act(async () => save.click());
    expect(renameProject).toHaveBeenCalledWith(3, "shop", 0, false, false);
  });
});

describe("hostPathsRefusal", () => {
  it("explains only the host-paths 403", () => {
    expect(hostPathsRefusal(new ApiError(403, 'allowing host paths on a remote deploy requires write access to the "hosts" section'), "enable", "prod")).toContain("Allowing host paths on prod");
    expect(hostPathsRefusal(new ApiError(403, "read-only"), "keep", "prod")).toBeNull();
    expect(hostPathsRefusal(new ApiError(500, "host paths exploded"), "keep", "prod")).toBeNull();
    expect(hostPathsRefusal(new Error("host paths"), "keep", "prod")).toBeNull();
  });
});

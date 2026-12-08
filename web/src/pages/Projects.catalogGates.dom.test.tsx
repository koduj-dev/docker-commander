/** @vitest-environment happy-dom */
import { describe, it, expect, beforeEach, afterEach, vi } from "vitest";
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { MemoryRouter } from "react-router-dom";
import { DialogProvider } from "../components/Dialog";
import { ProjectEditor, Projects } from "./Projects";
import { resetAccessCache } from "../auth/access";
import type { Project } from "../lib/types";

// Presets, service blocks and shared definitions apply to every host. Inside
// the Projects page the controls that create or delete one — "Save as preset"
// in the editor, "Custom service…" and "Delete template" in New project — are
// disabled with the reason for an account that writes Projects only on some
// hosts, and enabled for one that writes it everywhere.

const myAccess = vi.hoisted(() => vi.fn());

vi.mock("../lib/api", async (importOriginal) => {
  const actual = await importOriginal<typeof import("../lib/api")>();
  return {
    ...actual,
    api: {
      ...actual.api,
      myAccess,
      hosts: () => Promise.resolve([]),
      projects: () => Promise.resolve({ composeAvailable: true, projects: [] }),
      stacks: () => Promise.resolve([]),
      backupJobs: () => Promise.resolve([]),
      projectTemplates: () => Promise.resolve([{ id: "7", name: "mine", description: "", source: "user", deletable: true }]),
      serviceBlocks: () => Promise.resolve([]),
      composeFragments: () => Promise.resolve([]),
      projectProfiles: () => Promise.resolve({ profiles: [] }),
      projectFiles: () => Promise.resolve([{ name: "compose.yml", content: "services: {}\n", size: 13, isDir: false }]),
      listProjectSecrets: () => Promise.resolve([]),
      projectDownloadUrl: () => "/dl",
      projectFileDownloadUrl: () => "/dl",
      savePrefs: () => Promise.resolve(),
    },
  };
});
vi.mock("../lib/dockerEvents", () => ({ useDockerEventTick: () => 0 }));
vi.mock("../components/CodeEditor", () => ({
  CodeEditor: ({ value }: { value: string }) => <textarea data-testid="editor" value={value} readOnly />,
}));
vi.mock("../auth/AuthContext", () => ({ useAuth: () => ({ user: { id: 9, username: "u", role: "user", readOnly: false } }) }));

const access = (everywhere: boolean) => ({
  admin: false, readOnly: false, roles: [], sections: null,
  effective: [{ section: "projects", write: true, from: [], writeAllHosts: everywhere, writeHosts: everywhere ? [] : [2] }],
});

let container: HTMLDivElement;
let root: Root;

const byText = (t: string) => [...container.querySelectorAll("button")].find((b) => b.textContent?.trim().startsWith(t)) as HTMLButtonElement | undefined;
// Gated buttons carry the reason as their title once blocked, so they're found
// by their icon/row instead.
const templateDelete = () => {
  const row = [...container.querySelectorAll("div.rounded-lg.border")].find((d) => d.textContent?.includes("mine"))!;
  return row.querySelector("button.text-danger") as HTMLButtonElement;
};
const presetButton = () => container.querySelector("svg.lucide-layout-template")!.closest("button") as HTMLButtonElement;
const disabledWithReason = (b: HTMLButtonElement) => b.disabled && b.title.includes("on every host");

async function openNewProject() {
  await act(async () => root.render(<MemoryRouter><DialogProvider><Projects /></DialogProvider></MemoryRouter>));
  await act(async () => byText("New project")!.click());
  await act(async () => {});
}

async function toBuilder() {
  await act(async () => byText("Builder")!.click());
}

const project = { id: 7, name: "shop", slug: "shop", composeFile: "compose.yml", hostId: 2, allowRemoteHostPaths: false, lastDeployedProfiles: [] } as unknown as Project;

async function renderEditor() {
  await act(async () => root.render(
    <MemoryRouter><DialogProvider>
      <ProjectEditor project={project} composeAvailable deployed={false} onClose={() => {}} onOutput={() => {}} />
    </DialogProvider></MemoryRouter>,
  ));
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

describe("New project: catalog controls", () => {
  it("disables Delete template and Custom service… for a host-scoped writer", async () => {
    myAccess.mockResolvedValue(access(false));
    await openNewProject();
    expect(disabledWithReason(templateDelete())).toBe(true);
    await toBuilder();
    expect(disabledWithReason(byText("Custom service…")!)).toBe(true);
  });

  it("enables them for a writer on every host", async () => {
    myAccess.mockResolvedValue(access(true));
    await openNewProject();
    expect(templateDelete().disabled).toBe(false);
    expect(templateDelete().title).toBe("Delete template");
    await toBuilder();
    expect(byText("Custom service…")!.disabled).toBe(false);
  });
});

describe("Project editor: Save as preset", () => {
  it("is disabled with the reason for a host-scoped writer", async () => {
    myAccess.mockResolvedValue(access(false));
    await renderEditor();
    expect(disabledWithReason(presetButton())).toBe(true);
  });

  it("is enabled for a writer on every host", async () => {
    myAccess.mockResolvedValue(access(true));
    await renderEditor();
    expect(presetButton().title).toBe("Save as preset");
    expect(presetButton().disabled).toBe(false);
  });
});

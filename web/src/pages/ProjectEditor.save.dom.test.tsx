/** @vitest-environment happy-dom */
import { describe, it, expect, beforeEach, afterEach, vi } from "vitest";
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { MemoryRouter } from "react-router-dom";
import { DialogProvider } from "../components/Dialog";
import { ProjectEditor } from "./Projects";
import type { Project, ProjectFile } from "../lib/types";

// Two editor defects from the 2026-11-29 review:
//  - #398: text typed while Save was in flight was replaced by the saved copy
//    when the reload after the save landed.
//  - #392: Down (docker compose down) ran with one click, right next to Deploy.

const projectFiles = vi.hoisted(() => vi.fn());
const writeProjectFile = vi.hoisted(() => vi.fn());
const downProject = vi.hoisted(() => vi.fn());
const deleteProjectFile = vi.hoisted(() => vi.fn());

vi.mock("../lib/api", async (importOriginal) => {
  const actual = await importOriginal<typeof import("../lib/api")>();
  return {
    ...actual,
    api: {
      ...actual.api,
      projectProfiles: vi.fn().mockResolvedValue({ profiles: [] }),
      projectFiles,
      writeProjectFile,
      downProject,
      deleteProjectFile,
      listProjectSecrets: vi.fn().mockResolvedValue([]),
      projectDownloadUrl: () => "/dl",
      projectFileDownloadUrl: () => "/dl",
      savePrefs: () => Promise.resolve(),
    },
  };
});

// CodeMirror can't be typed into from a DOM test; a textarea with the same
// value/onChange contract stands in for it.
vi.mock("../components/CodeEditor", () => ({
  CodeEditor: ({ value, onChange }: { value: string; onChange: (v: string) => void }) => (
    <textarea data-testid="editor" value={value} onChange={(e) => onChange(e.target.value)} />
  ),
}));

const project = {
  id: 7, name: "shop", slug: "shop", composeFile: "compose.yml", hostId: 0, allowRemoteHostPaths: false,
  lastDeployedProfiles: [],
} as unknown as Project;

const file = (content: string, name = "compose.yml"): ProjectFile => ({ name, content, size: content.length, isDir: false } as ProjectFile);

// openFile clicks a file in the tree; a "discard?" confirm is accepted.
async function openFile(name: string) {
  const row = [...container.querySelectorAll("div.cursor-pointer")].find((d) => d.textContent?.trim().startsWith(name)) as HTMLElement;
  await act(async () => row.click());
  const discard = [...container.querySelectorAll("form button")].find((b) => b.textContent?.trim() === "Discard") as HTMLButtonElement | undefined;
  if (discard) await act(async () => discard.click());
}

let container: HTMLDivElement;
let root: Root;

const editor = () => container.querySelector('[data-testid="editor"]') as HTMLTextAreaElement;

function type(value: string) {
  const el = editor();
  const setter = Object.getOwnPropertyDescriptor(HTMLTextAreaElement.prototype, "value")!.set!;
  setter.call(el, value);
  el.dispatchEvent(new Event("input", { bubbles: true }));
}

const buttonText = (t: string) => [...container.querySelectorAll("button")].find((b) => b.textContent?.trim() === t) as HTMLButtonElement | undefined;

async function render(deployed = false) {
  await act(async () => {
    root.render(
      <MemoryRouter>
        <DialogProvider>
          <ProjectEditor project={project} composeAvailable deployed={deployed} onClose={() => {}} onOutput={() => {}} />
        </DialogProvider>
      </MemoryRouter>,
    );
  });
  // The lazy editor resolves on a later tick.
  for (let i = 0; i < 5 && !editor(); i++) await act(async () => { await new Promise((r) => setTimeout(r, 10)); });
}

beforeEach(() => {
  (globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
  projectFiles.mockResolvedValue([file("v1\n")]);
  container = document.createElement("div");
  document.body.appendChild(container);
  root = createRoot(container);
});
afterEach(() => { act(() => root.unmount()); container.remove(); vi.clearAllMocks(); });

describe("ProjectEditor save race (#398)", () => {
  it("keeps what was typed while the save was in flight", async () => {
    await render();
    expect(editor().value).toBe("v1\n");

    let finishWrite: () => void = () => {};
    writeProjectFile.mockReturnValue(new Promise<void>((res) => { finishWrite = res; }));
    await act(async () => type("v2\n"));
    await act(async () => buttonText("Save")!.click());
    expect(writeProjectFile).toHaveBeenCalledWith(7, "compose.yml", "v2\n");

    // Typing continues while the request is out.
    await act(async () => type("v2\nmore\n"));
    projectFiles.mockResolvedValue([file("v2\n")]); // the server now holds what was saved
    await act(async () => finishWrite());
    await act(async () => {});

    expect(editor().value).toBe("v2\nmore\n");
    // ...and it is unsaved, which it is: Save is offered again.
    expect(buttonText("Save")!.disabled).toBe(false);
  });

  it("takes the server's copy when nothing was typed during the save", async () => {
    await render();
    writeProjectFile.mockResolvedValue(undefined);
    await act(async () => type("v2\n"));
    projectFiles.mockResolvedValue([file("v2\n")]);
    await act(async () => buttonText("Save")!.click());
    await act(async () => {});
    expect(editor().value).toBe("v2\n");
    expect(buttonText("Save")!.disabled).toBe(true); // clean
  });
});

describe("ProjectEditor save race: a deliberate revert (#398)", () => {
  it("keeps the original text typed back during the save, unsaved", async () => {
    projectFiles.mockResolvedValue([file("T0\n")]);
    await render();
    let finishWrite: () => void = () => {};
    writeProjectFile.mockReturnValue(new Promise<void>((res) => { finishWrite = res; }));
    await act(async () => type("T1\n"));
    await act(async () => buttonText("Save")!.click());
    await act(async () => type("T0\n")); // changed their mind mid-save
    projectFiles.mockResolvedValue([file("T1\n")]);
    await act(async () => finishWrite());
    await act(async () => {});
    expect(editor().value).toBe("T0\n");
    expect(buttonText("Save")!.disabled).toBe(false); // differs from the saved T1
  });
});

describe("ProjectEditor save race: switching files mid-save (#398)", () => {
  it("takes the saved copy when edits made during the save were discarded by switching away and back", async () => {
    projectFiles.mockResolvedValue([file("T0\n"), file("b\n", "b.txt")]);
    await render();
    let finishWrite: () => void = () => {};
    writeProjectFile.mockReturnValue(new Promise<void>((res) => { finishWrite = res; }));
    await act(async () => type("T1\n"));
    await act(async () => buttonText("Save")!.click());
    await act(async () => type("T2\n"));   // typed during the save…
    await openFile("b.txt");                // …then discarded
    await openFile("compose.yml");          // the stale list says T0
    projectFiles.mockResolvedValue([file("T1\n"), file("b\n", "b.txt")]);
    await act(async () => finishWrite());
    await act(async () => {});
    expect(editor().value).toBe("T1\n");
  });

  it("shows the server's copy when nothing was typed during the save", async () => {
    projectFiles.mockResolvedValue([file("T0\n")]);
    await render();
    let finishWrite: () => void = () => {};
    writeProjectFile.mockReturnValue(new Promise<void>((res) => { finishWrite = res; }));
    await act(async () => type("T1\n"));
    await act(async () => buttonText("Save")!.click());
    projectFiles.mockResolvedValue([file("T1 stored\n")]);
    await act(async () => finishWrite());
    await act(async () => {});
    expect(editor().value).toBe("T1 stored\n");
  });

  it("takes the saved copy when the file was reopened from the stale list during the save", async () => {
    projectFiles.mockResolvedValue([file("T0\n"), file("b\n", "b.txt")]);
    await render();
    let finishWrite: () => void = () => {};
    writeProjectFile.mockReturnValue(new Promise<void>((res) => { finishWrite = res; }));
    await act(async () => type("T1\n"));
    await act(async () => buttonText("Save")!.click());
    await openFile("b.txt");          // away, discarding nothing new
    await openFile("compose.yml");    // back: the stale list still says T0
    expect(editor().value).toBe("T0\n");
    projectFiles.mockResolvedValue([file("T1\n"), file("b\n", "b.txt")]);
    await act(async () => finishWrite());
    await act(async () => {});
    expect(editor().value).toBe("T1\n");
    expect(buttonText("Save")!.disabled).toBe(true); // not dirty: the server has T1
  });

  it("leaves the file opened during the save open, with its text", async () => {
    projectFiles.mockResolvedValue([file("T0\n"), file("b\n", "b.txt")]);
    await render();
    let finishWrite: () => void = () => {};
    writeProjectFile.mockReturnValue(new Promise<void>((res) => { finishWrite = res; }));
    await act(async () => type("T1\n"));
    await act(async () => buttonText("Save")!.click());
    await openFile("b.txt");
    await act(async () => type("b edited\n"));
    projectFiles.mockResolvedValue([file("T1\n"), file("b\n", "b.txt")]);
    await act(async () => finishWrite());
    await act(async () => {});
    expect(editor().value).toBe("b edited\n");
    const active = container.querySelector("div.cursor-pointer.bg-accent\\/15");
    expect(active?.textContent).toContain("b.txt");
  });
});

describe("ProjectEditor Down (#392)", () => {
  it("asks before docker compose down, and cancelling runs nothing", async () => {
    await render(true);
    await act(async () => buttonText("Down")!.click());
    expect(downProject).not.toHaveBeenCalled();
    expect(container.textContent).toContain("docker compose down");
    await act(async () => buttonText("Cancel")!.click());
    expect(downProject).not.toHaveBeenCalled();
  });

  it("runs down once confirmed", async () => {
    downProject.mockResolvedValue({ ok: true, output: "" });
    await render(true);
    await act(async () => buttonText("Down")!.click());
    const confirm = [...container.querySelectorAll("form button")].find((b) => b.textContent?.trim() === "Down") as HTMLButtonElement;
    await act(async () => confirm.click());
    expect(downProject).toHaveBeenCalledWith(7);
  });
});

// The saved file deleted (another tab) before the reload after the save: the
// editor falls back to another file, and must not carry the vanished file's
// text into it — Save would then write it over that file.
describe("ProjectEditor: the saved file vanished before the reload", () => {
  async function saveB(typeDuring?: string) {
    projectFiles.mockResolvedValue([file("C0\n"), file("b\n", "b.txt")]);
    await render();
    await openFile("b.txt");
    let finishWrite: () => void = () => {};
    writeProjectFile.mockReturnValue(new Promise<void>((res) => { finishWrite = res; }));
    await act(async () => type("B1\n"));
    await act(async () => buttonText("Save")!.click());
    if (typeDuring !== undefined) await act(async () => type(typeDuring));
    projectFiles.mockResolvedValue([file("C0\n")]); // b.txt deleted meanwhile
    await act(async () => finishWrite());
    await act(async () => {});
  }

  it("opens the fallback file with its own content when nothing was typed", async () => {
    await saveB();
    expect(editor().value).toBe("C0\n");
    expect(buttonText("Save")!.disabled).toBe(true);
  });

  it("keeps what was typed since the save under its own name, as a new unsaved file", async () => {
    await saveB("B2\n");
    expect(editor().value).toBe("B2\n");
    writeProjectFile.mockResolvedValue(undefined);
    await act(async () => buttonText("Save")!.click());
    expect(writeProjectFile).toHaveBeenLastCalledWith(7, "b.txt", "B2\n");
  });

  // An emptied draft is still a change for a file that no longer exists: the
  // missing file must be savable, recreated empty.
  it("lets an emptied draft of the vanished file be saved", async () => {
    await saveB("");
    expect(editor().value).toBe("");
    expect(buttonText("Save")!.disabled).toBe(false);
    writeProjectFile.mockResolvedValue(undefined);
    await act(async () => buttonText("Save")!.click());
    expect(writeProjectFile).toHaveBeenLastCalledWith(7, "b.txt", "");
  });
});

// Only a reload after a save keeps a vanished file open: deleting the open
// file, edited or not, moves on to another file.
describe("ProjectEditor: deleting the open file", () => {
  it("opens another file even with edits in the deleted one", async () => {
    projectFiles.mockResolvedValue([file("C0\n"), file("b\n", "b.txt")]);
    await render();
    await openFile("b.txt");
    await act(async () => type("B1\n"));
    deleteProjectFile.mockResolvedValue(undefined);
    projectFiles.mockResolvedValue([file("C0\n")]);
    const row = [...container.querySelectorAll("div.cursor-pointer")].find((d) => d.textContent?.trim().startsWith("b.txt"))!;
    await act(async () => (row.querySelector('button[title="Delete file"]') as HTMLButtonElement).click());
    await act(async () => ([...container.querySelectorAll("form button")].find((b) => b.textContent?.trim() === "Delete") as HTMLButtonElement).click());
    await act(async () => {});
    expect(editor().value).toBe("C0\n");
  });
});

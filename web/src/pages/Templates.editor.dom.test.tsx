/** @vitest-environment happy-dom */
import { describe, it, expect, beforeEach, afterEach, vi } from "vitest";
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { MemoryRouter } from "react-router-dom";
import { DialogProvider } from "../components/Dialog";
import { TemplateFilesModal } from "./Templates";
import type { ProjectFile, ProjectTemplateMeta } from "../lib/types";

// The template editor had the project editor's save race (#398): the reload
// after a save replaced text typed while the save was in flight, and could
// leave a reopened file stale.

const templateFiles = vi.hoisted(() => vi.fn());
const writeTemplateFile = vi.hoisted(() => vi.fn());
const deleteTemplateFile = vi.hoisted(() => vi.fn());

vi.mock("../lib/api", async (importOriginal) => {
  const actual = await importOriginal<typeof import("../lib/api")>();
  return { ...actual, api: { ...actual.api, templateFiles, writeTemplateFile, deleteTemplateFile, myAccess: () => Promise.resolve({ admin: true }), hosts: () => Promise.resolve([]) } };
});
vi.mock("../components/CodeEditor", () => ({
  CodeEditor: ({ value, onChange }: { value: string; onChange: (v: string) => void }) => (
    <textarea data-testid="editor" value={value} onChange={(e) => onChange(e.target.value)} />
  ),
}));
vi.mock("../auth/AuthContext", () => ({ useAuth: () => ({ user: { id: 1, username: "a", role: "admin", readOnly: false } }) }));

const tpl: ProjectTemplateMeta = { id: "t1", name: "web", description: "", source: "user", deletable: true };
const file = (content: string, name = "compose.yml"): ProjectFile => ({ name, content, size: content.length, isDir: false } as ProjectFile);

let container: HTMLDivElement;
let root: Root;

const editor = () => container.querySelector('[data-testid="editor"]') as HTMLTextAreaElement;
const saveButton = () => [...container.querySelectorAll("button")].find((b) => b.textContent?.trim() === "Save") as HTMLButtonElement;
function type(value: string) {
  const el = editor();
  Object.getOwnPropertyDescriptor(HTMLTextAreaElement.prototype, "value")!.set!.call(el, value);
  el.dispatchEvent(new Event("input", { bubbles: true }));
}
async function openFile(name: string) {
  const row = [...container.querySelectorAll("div.cursor-pointer")].find((d) => d.textContent?.trim().startsWith(name)) as HTMLElement;
  await act(async () => row.click());
  const discard = [...container.querySelectorAll("form button")].find((b) => b.textContent?.trim() === "Discard") as HTMLButtonElement | undefined;
  if (discard) await act(async () => discard.click());
}

beforeEach(async () => {
  (globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
  templateFiles.mockResolvedValue([file("T0\n"), file("b\n", "b.txt")]);
  container = document.createElement("div");
  document.body.appendChild(container);
  root = createRoot(container);
  await act(async () => {
    root.render(<MemoryRouter><DialogProvider><TemplateFilesModal template={tpl} onClose={() => {}} /></DialogProvider></MemoryRouter>);
  });
  for (let i = 0; i < 5 && !editor(); i++) await act(async () => { await new Promise((r) => setTimeout(r, 10)); });
});
afterEach(() => { act(() => root.unmount()); container.remove(); vi.clearAllMocks(); });

function pendingWrite(): () => void {
  let finish: () => void = () => {};
  writeTemplateFile.mockReturnValue(new Promise<void>((res) => { finish = res; }));
  return () => finish();
}

describe("TemplateFilesModal save race", () => {
  it("keeps what was typed while the save was in flight", async () => {
    const finish = pendingWrite();
    await act(async () => type("T1\n"));
    await act(async () => saveButton().click());
    await act(async () => type("T1\nmore\n"));
    templateFiles.mockResolvedValue([file("T1\n"), file("b\n", "b.txt")]);
    await act(async () => finish());
    await act(async () => {});
    expect(editor().value).toBe("T1\nmore\n");
  });

  it("keeps the original text typed back during the save", async () => {
    const finish = pendingWrite();
    await act(async () => type("T1\n"));
    await act(async () => saveButton().click());
    await act(async () => type("T0\n"));
    templateFiles.mockResolvedValue([file("T1\n"), file("b\n", "b.txt")]);
    await act(async () => finish());
    await act(async () => {});
    expect(editor().value).toBe("T0\n");
  });

  it("takes the saved copy when edits made during the save were discarded by switching away and back", async () => {
    const finish = pendingWrite();
    await act(async () => type("T1\n"));
    await act(async () => saveButton().click());
    await act(async () => type("T2\n"));   // typed during the save…
    await openFile("b.txt");                // …then discarded
    await openFile("compose.yml");          // the stale list says T0
    templateFiles.mockResolvedValue([file("T1\n"), file("b\n", "b.txt")]);
    await act(async () => finish());
    await act(async () => {});
    expect(editor().value).toBe("T1\n");
  });

  it("shows the server's copy when nothing was typed during the save", async () => {
    const finish = pendingWrite();
    await act(async () => type("T1\n"));
    await act(async () => saveButton().click());
    // What the server holds now — another tab's write, or its own rewrite.
    templateFiles.mockResolvedValue([file("T1 stored\n"), file("b\n", "b.txt")]);
    await act(async () => finish());
    await act(async () => {});
    expect(editor().value).toBe("T1 stored\n");
  });

  it("takes the saved copy when the file was reopened from the stale list", async () => {
    const finish = pendingWrite();
    await act(async () => type("T1\n"));
    await act(async () => saveButton().click());
    await openFile("b.txt");
    await openFile("compose.yml");
    expect(editor().value).toBe("T0\n");
    templateFiles.mockResolvedValue([file("T1\n"), file("b\n", "b.txt")]);
    await act(async () => finish());
    await act(async () => {});
    expect(editor().value).toBe("T1\n");
  });

  it("leaves the file opened during the save open", async () => {
    const finish = pendingWrite();
    await act(async () => type("T1\n"));
    await act(async () => saveButton().click());
    await openFile("b.txt");
    templateFiles.mockResolvedValue([file("T1\n"), file("b\n", "b.txt")]);
    await act(async () => finish());
    await act(async () => {});
    expect(editor().value).toBe("b\n");
    const active = container.querySelector("div.cursor-pointer.bg-accent\\/15");
    expect(active?.textContent).toContain("b.txt"); // still b.txt, not pulled back to the saved file
  });
});

// The saved file deleted (another tab) before the reload after the save: the
// editor falls back to another file, and must not carry the vanished file's
// text into it — Save would then write it over that file.
describe("TemplateFilesModal: the saved file vanished before the reload", () => {
  it("opens the fallback file with its own content when nothing was typed", async () => {
    await openFile("b.txt");
    const finish = pendingWrite();
    await act(async () => type("B1\n"));
    await act(async () => saveButton().click());
    templateFiles.mockResolvedValue([file("T0\n")]); // b.txt deleted meanwhile
    await act(async () => finish());
    await act(async () => {});
    expect(editor().value).toBe("T0\n");
    expect(saveButton().disabled).toBe(true);
  });

  it("keeps what was typed since the save under its own name, as a new unsaved file", async () => {
    await openFile("b.txt");
    const finish = pendingWrite();
    await act(async () => type("B1\n"));
    await act(async () => saveButton().click());
    await act(async () => type("B2\n"));
    templateFiles.mockResolvedValue([file("T0\n")]);
    await act(async () => finish());
    await act(async () => {});
    expect(editor().value).toBe("B2\n");
    writeTemplateFile.mockResolvedValue(undefined);
    await act(async () => saveButton().click());
    expect(writeTemplateFile).toHaveBeenLastCalledWith("t1", "b.txt", "B2\n");
  });

  it("lets an emptied draft of the vanished file be saved", async () => {
    await openFile("b.txt");
    const finish = pendingWrite();
    await act(async () => type("B1\n"));
    await act(async () => saveButton().click());
    await act(async () => type(""));
    templateFiles.mockResolvedValue([file("T0\n")]);
    await act(async () => finish());
    await act(async () => {});
    expect(editor().value).toBe("");
    expect(saveButton().disabled).toBe(false);
    writeTemplateFile.mockResolvedValue(undefined);
    await act(async () => saveButton().click());
    expect(writeTemplateFile).toHaveBeenLastCalledWith("t1", "b.txt", "");
  });
});

// Only a reload after a save keeps a vanished file open: deleting the open
// file, edited or not, moves on to another file.
describe("TemplateFilesModal: deleting the open file", () => {
  it("opens another file even with edits in the deleted one", async () => {
    await openFile("b.txt");
    await act(async () => type("B1\n"));
    deleteTemplateFile.mockResolvedValue(undefined);
    templateFiles.mockResolvedValue([file("T0\n")]);
    const row = [...container.querySelectorAll("div.cursor-pointer")].find((d) => d.textContent?.trim().startsWith("b.txt"))!;
    await act(async () => (row.querySelector('button[title="Delete file"]') as HTMLButtonElement).click());
    await act(async () => ([...container.querySelectorAll("form button")].find((b) => b.textContent?.trim() === "Delete") as HTMLButtonElement).click());
    await act(async () => {});
    expect(editor().value).toBe("T0\n");
  });
});

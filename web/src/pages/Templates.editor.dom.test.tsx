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

vi.mock("../lib/api", async (importOriginal) => {
  const actual = await importOriginal<typeof import("../lib/api")>();
  return { ...actual, api: { ...actual.api, templateFiles, writeTemplateFile, myAccess: () => Promise.resolve({ admin: true }), hosts: () => Promise.resolve([]) } };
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

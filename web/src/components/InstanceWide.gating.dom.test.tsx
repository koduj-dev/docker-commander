/** @vitest-environment happy-dom */
import { describe, it, expect, beforeEach, afterEach, vi } from "vitest";
import { act, type ReactElement } from "react";
import { createRoot, type Root } from "react-dom/client";
import { MemoryRouter } from "react-router-dom";
import { DialogProvider } from "./Dialog";
import { ParseRulesModal } from "./ParseRulesModal";
import { Templates } from "../pages/Templates";
import { Rules } from "../pages/Alerts";
import { Registries } from "../pages/Registries";
import { resetAccessCache } from "../auth/access";

// Records that apply to every host (log parse rules, templates, blocks,
// definitions, alert rules, registries) take changes only from an account that
// writes the section on every host. Every control that changes one is
// disabled — not hidden — with the reason, for an account limited to some
// hosts; and enabled for one that writes everywhere.

const myAccess = vi.hoisted(() => vi.fn());
const updateAlertRule = vi.hoisted(() => vi.fn());

vi.mock("../lib/api", async (importOriginal) => {
  const actual = await importOriginal<typeof import("../lib/api")>();
  return {
    ...actual,
    api: {
      ...actual.api,
      myAccess,
      hosts: () => Promise.resolve([]),
      parseRules: () => Promise.resolve([{ id: 1, name: "nginx", pattern: "(?<ip>\\S+)" }]),
      projectTemplates: () => Promise.resolve([{ id: "7", name: "mine", description: "", source: "user", deletable: true }]),
      serviceBlocks: () => Promise.resolve([{ id: "8", name: "redis", description: "", service: "redis", source: "user", deletable: true }]),
      composeFragments: () => Promise.resolve([{ id: "9", name: "pgcommon", description: "", content: "x-pg: &pg\n  restart: \"no\"\n", source: "user", deletable: true }]),
      serviceBlock: () => Promise.resolve({ id: "8", name: "redis", description: "", service: "redis", source: "user", deletable: true, yaml: "  redis:\n    image: redis\n", volumes: [] }),
      composeFragment: () => Promise.resolve({ id: "9", name: "pgcommon", description: "", source: "user", deletable: true, content: "x-pg: &pg\n" }),
      projectTemplate: () => Promise.resolve({ id: "7", name: "mine", files: [{ path: "compose.yml", content: "services: {}\n" }] }),
      templateFiles: () => Promise.resolve([{ name: "compose.yml", content: "services: {}\n", size: 13, isDir: false }]),
      alertRules: () => Promise.resolve([{ id: 3, name: "cpu", type: "resource", enabled: true, severity: "warning", metric: "cpu", threshold: 90, durationSec: 60, cooldownSec: 300, webhookIds: [] }, { id: 4, name: "gone", type: "state", target: "*", enabled: true, severity: "warning", config: "{}", cooldownSec: 300 }]),
      webhooks: () => Promise.resolve([]),
      updateAlertRule,
      registries: () => Promise.resolve([{ id: 1, name: "ghcr", address: "ghcr.io", username: "bot" }]),
    },
  };
});
vi.mock("./CodeEditor", () => ({
  CodeEditor: ({ value }: { value: string }) => <textarea data-testid="editor" value={value} readOnly />,
}));
vi.mock("../auth/AuthContext", () => ({ useAuth: () => ({ user: { id: 9, username: "u", role: "user", readOnly: false } }) }));

const SECTIONS = ["logs", "projects", "alerts", "registries"];
const access = (everywhere: boolean) => ({
  admin: false, readOnly: false, roles: [], sections: null,
  effective: SECTIONS.map((section) => ({ section, write: true, from: [], writeAllHosts: everywhere, writeHosts: everywhere ? [] : [2] })),
});

let container: HTMLDivElement;
let root: Root;

async function render(ui: ReactElement) {
  await act(async () => root.render(<MemoryRouter><DialogProvider>{ui}</DialogProvider></MemoryRouter>));
  await act(async () => {});
}
const byTitle = (t: string) => [...container.querySelectorAll("button")].filter((b) => b.title === t || b.dataset.label === t);
const disabledWithReason = (b: HTMLButtonElement) => b.disabled && b.title.includes("on every host");

beforeEach(() => {
  (globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
  resetAccessCache();
  container = document.createElement("div");
  document.body.appendChild(container);
  root = createRoot(container);
});
afterEach(() => { act(() => root.unmount()); container.remove(); vi.clearAllMocks(); });

const reasonButtons = () => [...container.querySelectorAll("button")].filter((b) => b.title.includes("on every host")) as HTMLButtonElement[];

describe("ParseRulesModal", () => {
  it("disables delete and save for a host-scoped writer, without hiding them", async () => {
    myAccess.mockResolvedValue(access(false));
    await render(<ParseRulesModal sample="" onClose={() => {}} onChanged={() => {}} />);
    const rule = [...container.querySelectorAll("div")].find((d) => d.textContent?.startsWith("nginx") && d.querySelector("button"))!;
    const del = rule.querySelector("button") as HTMLButtonElement;
    expect(disabledWithReason(del)).toBe(true);
    // Fill in a valid rule, so only the gate can be what keeps Save disabled.
    const fill = (el: HTMLInputElement, v: string) => {
      Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, "value")!.set!.call(el, v);
      el.dispatchEvent(new Event("input", { bubbles: true }));
    };
    const inputs = [...container.querySelectorAll("input")] as HTMLInputElement[];
    await act(async () => { fill(inputs[0], "mine"); fill(inputs[1], "(?<ip>\\S+)"); });
    const save = [...container.querySelectorAll("button.btn-primary")].pop() as HTMLButtonElement;
    expect(disabledWithReason(save)).toBe(true);
    expect(container.querySelector('[role="note"]')).not.toBeNull();
  });

  it("leaves them enabled for a writer on every host", async () => {
    myAccess.mockResolvedValue(access(true));
    await render(<ParseRulesModal sample="" onClose={() => {}} onChanged={() => {}} />);
    expect(byTitle("Delete")[0].disabled).toBe(false);
    const inputs = [...container.querySelectorAll("input")] as HTMLInputElement[];
    await act(async () => {
      for (const [el, v] of [[inputs[0], "mine"], [inputs[1], "(?<ip>\\S+)"]] as const) {
        Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, "value")!.set!.call(el, v);
        el.dispatchEvent(new Event("input", { bubbles: true }));
      }
    });
    expect(([...container.querySelectorAll("button.btn-primary")].pop() as HTMLButtonElement).disabled).toBe(false);
    expect(container.querySelector('[role="note"]')).toBeNull();
  });
});

describe("Templates", () => {
  it("disables duplicate, rename and delete, and opens files read-only", async () => {
    myAccess.mockResolvedValue(access(false));
    await render(<Templates />);
    const card = [...container.querySelectorAll(".card")].find((c) => c.textContent?.includes("mine"))!;
    const buttons = [...card.querySelectorAll("button")] as HTMLButtonElement[];
    // View instead of Edit, then duplicate, rename, delete all disabled.
    expect(buttons[0].title).toBe("View files");
    expect(buttons.slice(1).every(disabledWithReason)).toBe(true);
    expect(buttons.length).toBe(4);
  });

  it("disables service block duplicate and delete", async () => {
    myAccess.mockResolvedValue(access(false));
    await render(<Templates />);
    const tab = [...container.querySelectorAll("button")].find((b) => b.textContent?.includes("Service blocks"))!;
    await act(async () => tab.click());
    const card = [...container.querySelectorAll(".card")].find((c) => c.textContent?.includes("redis"))!;
    const buttons = [...card.querySelectorAll("button")] as HTMLButtonElement[];
    expect(buttons[0].title).toBe("View");
    expect(buttons.slice(1).every(disabledWithReason)).toBe(true);
  });

  it("offers them all to a writer on every host", async () => {
    myAccess.mockResolvedValue(access(true));
    await render(<Templates />);
    expect(reasonButtons()).toEqual([]);
    const card = [...container.querySelectorAll(".card")].find((c) => c.textContent?.includes("mine"))!;
    expect(card.querySelector("button")!.title).toBe("Edit files");
  });
});

const tabTo = async (label: string) => {
  const tab = [...container.querySelectorAll("button")].find((b) => b.textContent?.includes(label))!;
  await act(async () => tab.click());
};
const cardOf = (name: string) => [...container.querySelectorAll(".card")].find((c) => c.textContent?.includes(name))!;
const saveButtons = () => [...container.querySelectorAll("button")].filter((b) => /^\s*Save\b/.test(b.textContent ?? ""));

// The read-only modals: a host-scoped writer may open a user record to look,
// but nothing in it may be saved.
describe("Templates: opening a user record without write on every host", () => {
  it("opens a user preset read-only, saying why", async () => {
    myAccess.mockResolvedValue(access(false));
    await render(<Templates />);
    await act(async () => (cardOf("mine").querySelector("button") as HTMLButtonElement).click());
    await act(async () => {});
    expect(container.textContent).toContain("Read-only: ");
    expect(container.textContent).not.toContain("Read-only built-in preset");
    expect(container.textContent).not.toContain("Editing template files");
    expect((container.querySelector('[data-testid="editor"]') as HTMLTextAreaElement).value).toBe("services: {}\n");
    expect(saveButtons()).toEqual([]);
  });

  it("opens a user service block read-only", async () => {
    myAccess.mockResolvedValue(access(false));
    await render(<Templates />);
    await tabTo("Service blocks");
    await act(async () => (cardOf("redis").querySelector("button") as HTMLButtonElement).click());
    await act(async () => {});
    expect(container.textContent).toContain("Service block");
    expect(container.textContent).not.toContain("Edit service block");
    expect(saveButtons()).toEqual([]);
    expect(container.querySelector('.fixed [role="note"]')?.textContent).toContain("on every host");
  });

  it("titles a user definition View and opens it read-only", async () => {
    myAccess.mockResolvedValue(access(false));
    await render(<Templates />);
    await tabTo("Shared definitions");
    const open = cardOf("pgcommon").querySelector("button") as HTMLButtonElement;
    expect(open.title).toBe("View");
    await act(async () => open.click());
    await act(async () => {});
    expect(container.textContent).not.toContain("Edit shared definition");
    expect(saveButtons()).toEqual([]);
    expect(container.querySelector('.fixed [role="note"]')?.textContent).toContain("on every host");
  });

  it("a writer on every host gets Edit and Save on all three", async () => {
    myAccess.mockResolvedValue(access(true));
    await render(<Templates />);
    await act(async () => (cardOf("mine").querySelector("button") as HTMLButtonElement).click());
    await act(async () => {});
    expect(container.textContent).toContain("Editing template files");
    expect(saveButtons().length).toBe(1);
    act(() => root.unmount());
    root = createRoot(container);
    await render(<Templates />);
    await tabTo("Service blocks");
    await act(async () => (cardOf("redis").querySelector("button") as HTMLButtonElement).click());
    await act(async () => {});
    expect(container.textContent).toContain("Edit service block");
    expect(saveButtons().length).toBe(1);
    act(() => root.unmount());
    root = createRoot(container);
    await render(<Templates />);
    await tabTo("Shared definitions");
    const open = cardOf("pgcommon").querySelector("button") as HTMLButtonElement;
    expect(open.title).toBe("Edit");
    await act(async () => open.click());
    await act(async () => {});
    expect(container.textContent).toContain("Edit shared definition");
    expect(saveButtons().length).toBe(1);
  });
});

describe("Alert rules", () => {
  it("disables toggle and delete, and opens a rule read-only", async () => {
    myAccess.mockResolvedValue(access(false));
    await render(<Rules />);
    const row = [...container.querySelectorAll("tr")].find((r) => r.textContent?.includes("cpu") && r.querySelector('button[aria-disabled="true"]'));
    expect(row).toBeDefined();
    const buttons = [...row!.querySelectorAll("button")] as HTMLButtonElement[];
    const view = buttons.find((b) => b.title === "View")!;
    expect(view.disabled).toBe(false);
    const others = buttons.filter((b) => b !== view);
    expect(others.length).toBeGreaterThanOrEqual(2);
    expect(others.every(disabledWithReason)).toBe(true);
    await act(async () => view.click());
    const form = container.querySelector("form")!;
    const save = [...form.querySelectorAll("button")].find((b) => b.textContent?.includes("Save changes")) as HTMLButtonElement;
    expect(disabledWithReason(save)).toBe(true);
    // Text stays selectable and copyable: read-only, not disabled.
    const texts = [...form.querySelectorAll("input.input")] as HTMLInputElement[];
    expect(texts.length).toBeGreaterThan(0);
    expect(texts.every((i) => i.readOnly && !i.disabled)).toBe(true);
    expect(form.querySelector("fieldset")).toBeNull();
    const choices = [...form.querySelectorAll('select, input[type="checkbox"]')] as (HTMLSelectElement | HTMLInputElement)[];
    expect(choices.length).toBeGreaterThan(0);
    expect(choices.every((c) => c.disabled)).toBe(true);
    expect(form.querySelector('[role="note"]')?.textContent).toContain("on every host");
    // Enter in a field submits a form even with its button disabled.
    await act(async () => { form.dispatchEvent(new Event("submit", { bubbles: true, cancelable: true })); });
    expect(updateAlertRule).not.toHaveBeenCalled();
  });

  it("disables the event toggles of a state rule opened read-only", async () => {
    myAccess.mockResolvedValue(access(false));
    await render(<Rules />);
    const row = [...container.querySelectorAll("tr")].find((r) => r.textContent?.includes("gone"))!;
    await act(async () => (row.querySelector('button[title="View"]') as HTMLButtonElement).click());
    const form = container.querySelector("form")!;
    const toggles = [...form.querySelectorAll('button[type="button"]')].filter((b) => b.textContent?.trim() !== "Close") as HTMLButtonElement[];
    expect(toggles.length).toBeGreaterThan(0);
    expect(toggles.every((b) => b.disabled)).toBe(true);
  });

  it("leaves them enabled for a writer on every host, and Edit opens an editable rule", async () => {
    myAccess.mockResolvedValue(access(true));
    await render(<Rules />);
    expect(reasonButtons()).toEqual([]);
    const edit = byTitle("Edit")[0];
    await act(async () => edit.click());
    const form = container.querySelector("form")!;
    const save = [...form.querySelectorAll("button")].find((b) => b.textContent?.includes("Save changes")) as HTMLButtonElement;
    expect(save.disabled).toBe(false);
    expect([...form.querySelectorAll("input.input")].some((i) => (i as HTMLInputElement).readOnly)).toBe(false);
    expect([...form.querySelectorAll("select")].some((c) => c.disabled)).toBe(false);
  });
});

describe("Registries", () => {
  it("disables delete for a host-scoped writer", async () => {
    myAccess.mockResolvedValue(access(false));
    await render(<Registries />);
    const del = [...container.querySelectorAll("button")].find((b) => b.querySelector("svg.lucide-trash2, svg.lucide-trash-2")) as HTMLButtonElement;
    expect(disabledWithReason(del)).toBe(true);
  });
});

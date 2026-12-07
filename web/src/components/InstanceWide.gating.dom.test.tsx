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
      composeFragments: () => Promise.resolve([]),
      alertRules: () => Promise.resolve([{ id: 3, name: "cpu", type: "resource", enabled: true, severity: "warning", metric: "cpu", threshold: 90, durationSec: 60, cooldownSec: 300, webhookIds: [] }]),
      webhooks: () => Promise.resolve([]),
      registries: () => Promise.resolve([{ id: 1, name: "ghcr", address: "ghcr.io", username: "bot" }]),
    },
  };
});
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

describe("Alert rules", () => {
  it("disables edit, toggle and delete of a rule", async () => {
    myAccess.mockResolvedValue(access(false));
    await render(<Rules />);
    const row = [...container.querySelectorAll("tr, .card")].find((r) => r.textContent?.includes("cpu") && r.querySelector('button[aria-disabled="true"]'));
    expect(row).toBeDefined();
    const buttons = [...row!.querySelectorAll("button")] as HTMLButtonElement[];
    expect(buttons.length).toBeGreaterThanOrEqual(3);
    expect(buttons.every(disabledWithReason)).toBe(true);
  });

  it("leaves them enabled for a writer on every host", async () => {
    myAccess.mockResolvedValue(access(true));
    await render(<Rules />);
    expect(reasonButtons()).toEqual([]);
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

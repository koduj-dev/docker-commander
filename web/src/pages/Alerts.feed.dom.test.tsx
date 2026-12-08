/** @vitest-environment happy-dom */
import { describe, it, expect, beforeEach, afterEach, vi } from "vitest";
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { MemoryRouter } from "react-router-dom";
import { Alerts } from "./Alerts";
import { DialogProvider } from "../components/Dialog";
import { api } from "../lib/api";
import { clearPrefs } from "../lib/prefs";
import { resetAlertStream } from "../lib/alertStream";
import type { AlertEvent } from "../lib/types";

// The feed hides "repeat" events by default (a condition still being true,
// re-announced every cooldown, buries the firing/resolved events people look
// for) and shows what kind of event a row is, and whether it was silenced, as
// icon flags in a column of their own instead of words beside the severity.

vi.mock("../lib/api", () => ({
  api: {
    alerts: vi.fn(),
    ackAllAlerts: vi.fn(),
    hosts: () => Promise.resolve([]),
    savePrefs: () => Promise.resolve({ ok: true }),
  },
}));
vi.mock("../auth/AuthContext", () => ({ useAuth: () => ({ user: { id: 1, username: "admin", role: "admin", sections: ["alerts"] } }) }));

const row = (id: number, kind: string, suppressed = false) =>
  ({
    id, ruleName: "Memory", severity: "warning", kind, hostId: 0, hostName: "local", containerName: "es01",
    message: "MEM high", createdAt: "2026-09-25T10:00:00Z", acknowledged: false, suppressed, type: "resource", deliveries: [],
  }) as unknown as AlertEvent;

let container: HTMLDivElement;
let root: Root;
const lastCall = () => vi.mocked(api.alerts).mock.calls.filter((c) => c[0] && (c[0] as { limit?: number }).limit === 50).at(-1)![0]!;

beforeEach(async () => {
  (globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
  clearPrefs();
  resetAlertStream();
  vi.mocked(api.alerts).mockResolvedValue({ events: [row(1, "firing"), row(2, "repeat", true)], total: 2, unread: 0, outstanding: 0 } as never);
  container = document.createElement("div");
  document.body.appendChild(container);
  root = createRoot(container);
  await act(async () => {
    root.render(<MemoryRouter><DialogProvider><Alerts /></DialogProvider></MemoryRouter>);
  });
});
afterEach(() => { act(() => root.unmount()); container.remove(); vi.clearAllMocks(); });

describe("Alerts feed: repeats", () => {
  it("hides repeats by default", () => {
    expect((lastCall() as { hideRepeats?: boolean }).hideRepeats).toBe(true);
  });

  it("'Show repeats' includes them again, and the choice is remembered", async () => {
    const box = [...container.querySelectorAll("label")].find((l) => l.textContent?.includes("Show repeats"))!.querySelector("input") as HTMLInputElement;
    await act(async () => box.click());
    expect((lastCall() as { hideRepeats?: boolean }).hideRepeats).toBe(false);
    const { getPref } = await import("../lib/prefs");
    expect(getPref("alerts.showRepeats", false)).toBe(true);
  });

  it("picking Repeat as the lifecycle shows them without the switch — you asked for exactly those", async () => {
    const select = [...container.querySelectorAll("label")].find((l) => l.textContent?.includes("Lifecycle"))!.querySelector("select") as HTMLSelectElement;
    const setter = Object.getOwnPropertyDescriptor(window.HTMLSelectElement.prototype, "value")!.set!;
    await act(async () => { setter.call(select, "repeat"); select.dispatchEvent(new Event("change", { bubbles: true })); });
    const p = lastCall() as { kind?: string; hideRepeats?: boolean };
    expect(p.kind).toBe("repeat");
    expect(p.hideRepeats).toBe(false);
  });
});

describe("Alerts feed: empty state with repeats hidden", () => {
  it("does not claim there are no alerts when only repeats could be hidden", async () => {
    vi.mocked(api.alerts).mockResolvedValue({ events: [], total: 0, unread: 0, outstanding: 0 } as never);
    act(() => root.unmount());
    root = createRoot(container);
    await act(async () => {
      root.render(<MemoryRouter><DialogProvider><Alerts /></DialogProvider></MemoryRouter>);
    });
    expect(container.textContent).toContain("Repeats are hidden");
  });
});

describe("Alerts feed: event flags", () => {
  it("shows repeat and silenced as icon flags in their own cell, not as words in the severity cell", () => {
    const repeatRow = [...container.querySelectorAll("tbody tr")][1];
    const cells = repeatRow.querySelectorAll("td");
    const severityCell = cells[1];
    const flagsCell = cells[2];
    expect(severityCell.textContent?.trim().toLowerCase()).toBe("warning"); // just the severity
    expect(flagsCell.querySelector('[aria-label="repeat"]')).not.toBeNull();
    expect(flagsCell.querySelector('[aria-label="silenced"]')).not.toBeNull();
    expect(repeatRow.textContent).not.toContain("silenced"); // no spelled-out badge anywhere
  });

  it("an ordinary firing event carries no flags", () => {
    const flags = [...container.querySelectorAll("tbody tr")][0].querySelectorAll("td")[2];
    expect(flags.querySelector("[aria-label]")).toBeNull();
  });
});

// With repeats hidden, the row that opened a condition is the only place that
// says it is still going on: how long, and how many times it was re-announced.
describe("Alerts feed: condition summary on the opening row", () => {
  const remount = async (events: AlertEvent[]) => {
    vi.mocked(api.alerts).mockResolvedValue({ events, total: events.length, unread: 0, outstanding: 0 } as never);
    act(() => root.unmount());
    root = createRoot(container);
    await act(async () => {
      root.render(<MemoryRouter><DialogProvider><Alerts /></DialogProvider></MemoryRouter>);
    });
  };
  const ago = (min: number) => new Date(Date.now() - min * 60_000).toISOString();
  const opener = (over: Partial<AlertEvent>) => ({ ...row(1, "firing"), createdAt: ago(27), ...over }) as AlertEvent;

  it("shows how long an unresolved condition has been firing and how often it repeated", async () => {
    await remount([opener({ ongoing: true, repeats: 12, lastRepeatAt: ago(1) })]);
    const tr = container.querySelector("tbody tr")!;
    expect(tr.querySelectorAll("td")[0].textContent).toContain("still firing · 27m");
    const flag = tr.querySelectorAll("td")[2].querySelector('[aria-label="repeated 12 times"]');
    expect(flag?.textContent).toBe("12");
    expect(flag?.getAttribute("title")).toContain("Repeated 12 times, last");
  });

  it("counts an escalated opener from the incident's start, not from the escalation", async () => {
    // Started 32 min ago (durationSec 300 when this event was emitted 27 min ago).
    await remount([opener({ kind: "escalated", durationSec: 300, ongoing: true })]);
    expect(container.querySelector("tbody tr")!.textContent).toContain("still firing · 32m");
    await act(async () => (container.querySelector("tbody tr") as HTMLElement).click());
    expect(document.body.textContent).toContain("Still firing for 32m");
  });

  it("says nothing extra for a condition that has ended or never repeated", async () => {
    await remount([opener({ ongoing: false, repeats: 0 })]);
    const tr = container.querySelector("tbody tr")!;
    expect(tr.textContent).not.toContain("still firing");
    expect(tr.querySelector('[aria-label^="repeated"]')).toBeNull();
  });

  it("repeats the summary in the detail view", async () => {
    await remount([opener({ ongoing: true, repeats: 1, lastRepeatAt: ago(1) })]);
    await act(async () => (container.querySelector("tbody tr") as HTMLElement).click());
    const text = document.body.textContent ?? "";
    expect(text).toContain("Still firing for 27m");
    expect(text).toMatch(/Repeats\s*1 — last/);
  });
});

// #400: a filter change and the alert poll both reload the feed, and nothing
// stopped a slow answer for the OLD filters from landing after the new one.
describe("Alerts feed: out-of-order answers", () => {
  it("keeps the newest request's rows when an older one answers last", async () => {
    let slow: (v: unknown) => void = () => {};
    vi.mocked(api.alerts)
      .mockReturnValueOnce(new Promise((res) => { slow = res; }) as never)
      .mockResolvedValueOnce({ events: [{ ...row(7, "firing"), containerName: "fresh-one" }], total: 1, unread: 0, outstanding: 0 } as never);
    const box = [...container.querySelectorAll("label")].find((l) => l.textContent?.includes("Show repeats"))!.querySelector("input") as HTMLInputElement;
    await act(async () => box.click()); // request A (slow), for showRepeats=true
    await act(async () => box.click()); // request B (fast), for showRepeats=false
    expect(container.textContent).toContain("fresh-one");
    await act(async () => slow({ events: [{ ...row(8, "firing"), containerName: "stale-one" }], total: 1, unread: 0, outstanding: 0 }));
    expect(container.textContent).toContain("fresh-one");
    expect(container.textContent).not.toContain("stale-one");
  });
});

// #391: a failed "Ack all" looked like it worked.
describe("Alerts feed: a failed Ack all", () => {
  it("shows the server's reason", async () => {
    vi.mocked(api.ackAllAlerts).mockRejectedValue(new Error("read-only"));
    const ack = [...container.querySelectorAll("button")].find((b) => b.textContent?.includes("Ack all")) as HTMLButtonElement;
    await act(async () => ack.click());
    const confirm = [...container.querySelectorAll("form button")].find((b) => b.textContent?.trim() === "Acknowledge all") as HTMLButtonElement;
    await act(async () => confirm.click());
    expect(container.textContent).toContain("Could not acknowledge the alerts");
    expect(container.textContent).toContain("read-only");
  });
});

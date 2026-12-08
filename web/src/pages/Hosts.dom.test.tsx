/** @vitest-environment happy-dom */
import { describe, it, expect, beforeEach, afterEach, vi } from "vitest";
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { MemoryRouter } from "react-router-dom";
import { DialogProvider } from "../components/Dialog";
import { Hosts, connectionEdit, shownAddressIsReal } from "./Hosts";
import { resetAccessCache } from "../auth/access";
import type { Host } from "../lib/types";

// A quarantined host is never dialled; until now only the API said so, and the
// Hosts page showed a host that silently never worked. The page must show the
// quarantine and its reason, and an admin must be able to fix a tcp host's
// connection there, with the server's refusal shown in place.

const hosts = vi.hoisted(() => vi.fn());
const updateHostConnection = vi.hoisted(() => vi.fn());
const deleteHost = vi.hoisted(() => vi.fn());
const myAccess = vi.hoisted(() => vi.fn());
const who = vi.hoisted(() => ({ role: "admin" }));

vi.mock("../lib/api", async (importOriginal) => {
  const actual = await importOriginal<typeof import("../lib/api")>();
  return { ...actual, api: { ...actual.api, hosts, updateHostConnection, deleteHost, myAccess } };
});
vi.mock("../auth/AuthContext", () => ({
  useAuth: () => ({ user: { id: 1, username: "u", role: who.role, readOnly: false } }),
}));

const quarantined: Host = {
  id: 4, name: "prod", kind: "tcp", address: "tcp://10.0.0.4:2375", reachable: true,
  quarantine: "the host's TLS came from DOCKER_* environment variables, which are no longer read",
};
const plain: Host = { id: 5, name: "edge", kind: "tcp", address: "tcp://10.0.0.5:2376", reachable: true };
const sshHost: Host = { id: 6, name: "box", kind: "ssh", address: "me@box", reachable: true };

let container: HTMLDivElement;
let root: Root;

async function render() {
  await act(async () => {
    root.render(<MemoryRouter><DialogProvider><Hosts /></DialogProvider></MemoryRouter>);
  });
}

const card = (name: string) => [...container.querySelectorAll(".card")].find((c) => c.querySelector(".font-medium")?.textContent?.includes(name)) as HTMLElement;
const editButton = (name: string) => card(name).querySelector('button[title^="Edit connection"]') as HTMLButtonElement | null;
const modal = () => container.querySelector("form.card") as HTMLFormElement;
const setField = (id: string, value: string) => {
  const el = container.querySelector(`#${id}`) as HTMLInputElement | HTMLTextAreaElement;
  const proto = el instanceof HTMLTextAreaElement ? HTMLTextAreaElement.prototype : HTMLInputElement.prototype;
  Object.getOwnPropertyDescriptor(proto, "value")!.set!.call(el, value);
  el.dispatchEvent(new Event("input", { bubbles: true }));
};
const saveButton = () => [...modal().querySelectorAll("button")].find((b) => b.textContent?.trim() === "Save") as HTMLButtonElement;

beforeEach(() => {
  (globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
  who.role = "admin";
  resetAccessCache();
  hosts.mockResolvedValue([quarantined, plain, sshHost]);
  container = document.createElement("div");
  document.body.appendChild(container);
  root = createRoot(container);
});
afterEach(() => { act(() => root.unmount()); container.remove(); vi.clearAllMocks(); });

describe("Hosts: quarantine", () => {
  it("shows a quarantined badge and the reason", async () => {
    await render();
    expect(card("prod").textContent).toContain("quarantined");
    expect(card("prod").textContent).toContain("DOCKER_* environment variables");
    expect(card("edge").textContent).not.toContain("quarantined");
  });

  it("tells a non-admin an admin has to lift it, and offers no connection edit", async () => {
    who.role = "user";
    myAccess.mockResolvedValue({ admin: false, readOnly: false, roles: [], sections: null, effective: [] });
    await render();
    expect(card("prod").textContent).toContain("An admin lifts it");
    expect(editButton("prod")).toBeNull();
  });
});

describe("Hosts: Edit connection", () => {
  it("is offered to an admin for tcp hosts only", async () => {
    await render();
    expect(editButton("prod")).not.toBeNull();
    expect(editButton("edge")).not.toBeNull();
    expect(editButton("box")).toBeNull();
  });

  it("sends only what changed and closes when the quarantine is lifted", async () => {
    updateHostConnection.mockResolvedValue({ ok: true, quarantine: "", lifted: true });
    await render();
    await act(async () => editButton("prod")!.click());
    expect(saveButton().disabled).toBe(true); // nothing changed yet
    await act(async () => setField("conn-ca", "-----BEGIN CERTIFICATE-----\nX\n-----END CERTIFICATE-----"));
    await act(async () => saveButton().click());
    expect(updateHostConnection).toHaveBeenCalledWith(4, { tlsCa: "-----BEGIN CERTIFICATE-----\nX\n-----END CERTIFICATE-----" });
    expect(modal()).toBeNull();
  });

  it("shows the server's validation error in place and keeps the form", async () => {
    updateHostConnection.mockRejectedValue(new Error("invalid connection settings: the address must be unix:///path/to.sock or tcp://host:port"));
    await render();
    await act(async () => editButton("edge")!.click());
    await act(async () => setField("conn-address", "http://edge:2376"));
    await act(async () => saveButton().click());
    expect(updateHostConnection).toHaveBeenCalledWith(5, { address: "http://edge:2376" });
    expect(modal().querySelector('[role="alert"]')?.textContent).toContain("the address must be unix:///path/to.sock or tcp://host:port");
    expect((container.querySelector("#conn-address") as HTMLInputElement).value).toBe("http://edge:2376");
  });

  it("says so when a save did not lift the quarantine", async () => {
    updateHostConnection.mockResolvedValue({ ok: true, quarantine: quarantined.quarantine, lifted: false });
    await render();
    await act(async () => editButton("prod")!.click());
    await act(async () => setField("conn-address", "tcp://10.0.0.4:2376"));
    await act(async () => saveButton().click());
    expect(modal().querySelector('[role="status"]')?.textContent).toContain("still quarantined");
  });
});

describe("Hosts: a failed delete", () => {
  it("says so instead of looking like it worked", async () => {
    deleteHost.mockRejectedValue(new Error("could not delete host"));
    await render();
    await act(async () => (card("edge").querySelector('button[title="Delete"]') as HTMLButtonElement).click());
    const confirm = [...container.querySelectorAll("form button")].find((b) => b.textContent?.trim() === "Delete") as HTMLButtonElement;
    await act(async () => confirm.click());
    expect(container.textContent).toContain("Could not delete the host");
  });
});

describe("Hosts: Add host needs Hosts write on every host", () => {
  it("is disabled for a host-scoped writer", async () => {
    who.role = "user";
    myAccess.mockResolvedValue({ admin: false, readOnly: false, roles: [], sections: null, effective: [{ section: "hosts", write: true, from: [], writeAllHosts: false, writeHosts: [5] }] });
    await render();
    await act(async () => {});
    const add = [...container.querySelectorAll("button")].find((b) => b.textContent?.includes("Add host")) as HTMLButtonElement;
    expect(add.disabled).toBe(true);
  });

  it("is enabled for a writer on every host", async () => {
    who.role = "user";
    myAccess.mockResolvedValue({ admin: false, readOnly: false, roles: [], sections: null, effective: [{ section: "hosts", write: true, from: [], writeAllHosts: true, writeHosts: [] }] });
    await render();
    await act(async () => {});
    const add = [...container.querySelectorAll("button")].find((b) => b.textContent?.includes("Add host")) as HTMLButtonElement;
    expect(add.disabled).toBe(false);
  });
});

describe("connection edit helpers", () => {
  it("never treats a redacted address as the real one", () => {
    expect(shownAddressIsReal({ address: "tcp://10.0.0.4:2376" })).toBe(true);
    expect(shownAddressIsReal({ address: "<redacted>" })).toBe(false);
    expect(shownAddressIsReal({ address: "tcp://h:2376/x?…" })).toBe(false);
    // A dropped user@ leaves no marker: only the server's flag says so.
    expect(shownAddressIsReal({ address: "tcp://docker.example:2376", addressRedacted: true })).toBe(false);
  });

  it("leaves out an unchanged address and empty TLS fields", () => {
    const none = { tlsCa: "", tlsCert: "", tlsKey: "" };
    expect(connectionEdit("tcp://h:2376", "tcp://h:2376", none)).toEqual({});
    expect(connectionEdit("tcp://h:2376", "  ", none)).toEqual({});
    expect(connectionEdit("tcp://h:2376", "tcp://h:2377", { ...none, tlsKey: "KEY" })).toEqual({ address: "tcp://h:2377", tlsKey: "KEY" });
  });
});

// A legacy host stored as tcp://user@docker.example:2376 is listed as
// tcp://docker.example:2376 — nothing in it says it was redacted. The corrected
// address is exactly that, and the admin must be able to save it.
describe("Edit connection of a host whose shown address was redacted", () => {
  it("doesn't prefill it, and sends the shown address when typed", async () => {
    const legacy: Host = { id: 7, name: "legacy", kind: "tcp", address: "tcp://docker.example:2376", addressRedacted: true, reachable: true, quarantine: "bad address" };
    hosts.mockResolvedValue([legacy]);
    updateHostConnection.mockResolvedValue({ lifted: true });
    await render();
    await act(async () => {});
    await act(async () => editButton("legacy")!.click());
    expect((container.querySelector("#conn-address") as HTMLInputElement).value).toBe("");
    await act(async () => setField("conn-address", "tcp://docker.example:2376"));
    expect(saveButton().disabled).toBe(false);
    await act(async () => saveButton().click());
    expect(updateHostConnection).toHaveBeenCalledWith(7, { address: "tcp://docker.example:2376" });
  });
});

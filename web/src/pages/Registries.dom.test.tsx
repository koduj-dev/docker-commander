/** @vitest-environment happy-dom */
import { describe, it, expect, beforeEach, afterEach, vi } from "vitest";
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { MemoryRouter } from "react-router-dom";
import { DialogProvider } from "../components/Dialog";
import { Registries } from "./Registries";
import { resetAccessCache } from "../auth/access";

// Registry credentials are used for pulls and pushes on every host, so the
// server takes changes only from an account that writes Registries on every
// host. A host-scoped writer was offered "Add registry" and then refused; and a
// failed delete looked like a successful one (#391).

const myAccess = vi.hoisted(() => vi.fn());
const deleteRegistry = vi.hoisted(() => vi.fn());

vi.mock("../lib/api", async (importOriginal) => {
  const actual = await importOriginal<typeof import("../lib/api")>();
  return {
    ...actual,
    api: { ...actual.api, myAccess, deleteRegistry, hosts: () => Promise.resolve([]), registries: () => Promise.resolve([{ id: 1, name: "ghcr", address: "ghcr.io", username: "bot" }]) },
  };
});
vi.mock("../auth/AuthContext", () => ({ useAuth: () => ({ user: { id: 9, username: "u", role: "user", readOnly: false } }) }));

let container: HTMLDivElement;
let root: Root;

async function render() {
  await act(async () => {
    root.render(<MemoryRouter><DialogProvider><Registries /></DialogProvider></MemoryRouter>);
  });
  await act(async () => {});
}
const addButton = () => [...container.querySelectorAll("button")].find((b) => b.textContent?.includes("Add registry")) as HTMLButtonElement;
const grant = (writeAllHosts: boolean) => ({ admin: false, readOnly: false, roles: [], sections: null, effective: [{ section: "registries", write: true, from: [], writeAllHosts, writeHosts: writeAllHosts ? [] : [2] }] });

beforeEach(() => {
  (globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
  resetAccessCache();
  container = document.createElement("div");
  document.body.appendChild(container);
  root = createRoot(container);
});
afterEach(() => { act(() => root.unmount()); container.remove(); vi.clearAllMocks(); });

describe("Registries: instance-wide write", () => {
  it("disables Add registry and explains why for a host-scoped writer", async () => {
    myAccess.mockResolvedValue(grant(false));
    await render();
    expect(addButton().disabled).toBe(true);
    expect(container.querySelector('[role="note"]')?.textContent).toContain("on every host");
  });

  it("offers it to a writer on every host", async () => {
    myAccess.mockResolvedValue(grant(true));
    await render();
    expect(addButton().disabled).toBe(false);
    expect(container.querySelector('[role="note"]')).toBeNull();
  });

  it("leaves it enabled while access can't be read: the server stays the gate", async () => {
    myAccess.mockRejectedValue(new Error("offline"));
    await render();
    expect(addButton().disabled).toBe(false);
  });
});

describe("Registries: a failed delete", () => {
  it("says the credentials were not deleted", async () => {
    myAccess.mockResolvedValue(grant(true));
    deleteRegistry.mockRejectedValue(new Error("this change applies to every host"));
    await render();
    await act(async () => (container.querySelector('button[title="Delete"]') as HTMLButtonElement).click());
    const confirm = [...container.querySelectorAll("form button")].find((b) => b.textContent?.trim() === "Delete") as HTMLButtonElement;
    await act(async () => confirm.click());
    expect(container.textContent).toContain("Could not delete the registry");
    expect(container.textContent).toContain("this change applies to every host");
  });
});

/** @vitest-environment happy-dom */
import { describe, it, expect, beforeEach, afterEach, vi } from "vitest";
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { MemoryRouter } from "react-router-dom";
import { Profile } from "./Profile";
import { DialogProvider } from "../components/Dialog";

// Profile → Access said "view and change" for any writable grant, even one
// whose write reaches only some hosts. It must say where the change applies.

vi.mock("../lib/api", () => ({
  api: {
    myAccess: () => Promise.resolve({
      admin: false, readOnly: false, roles: [], sections: null,
      effective: [
        { section: "containers", write: true, from: ["Ops"], allHosts: true, hosts: [], writeAllHosts: false, writeHosts: [2] },
        { section: "images", write: true, from: ["Ops"], allHosts: true, hosts: [], writeAllHosts: true, writeHosts: [] },
        // Write on the local host only, its row (id 1) listed: not "+ 1 host".
        { section: "networks", write: true, from: ["Ops"], allHosts: true, hosts: [], writeAllHosts: false, writeHosts: [1] },
        { section: "volumes", write: false, from: ["Ops"], allHosts: true, hosts: [], writeAllHosts: false, writeHosts: [] },
      ],
    }),
    sessions: () => Promise.resolve([]),
    factors: () => Promise.resolve([]),
    hosts: () => Promise.resolve([{ id: 1, name: "local", kind: "local", address: "" }, { id: 2, name: "staging", kind: "tcp", address: "" }]),
    passkeySupport: () => Promise.resolve({ available: true, reason: "" }),
    version: () => Promise.resolve({ version: "test" }),
  },
}));
vi.mock("../auth/AuthContext", () => ({
  useAuth: () => ({ user: { id: 1, username: "alice", role: "user", readOnly: false }, refresh: () => Promise.resolve() }),
}));

let container: HTMLDivElement;
let root: Root;

beforeEach(async () => {
  (globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
  container = document.createElement("div");
  document.body.appendChild(container);
  root = createRoot(container);
  await act(async () => {
    root.render(<MemoryRouter><DialogProvider><Profile /></DialogProvider></MemoryRouter>);
  });
  const tab = [...container.querySelectorAll("button")].find((b) => b.textContent?.startsWith("Access"))!;
  await act(async () => tab.click());
});
afterEach(() => { act(() => root.unmount()); container.remove(); });

const row = (label: string) => [...container.querySelectorAll("tr")].find((r) => r.querySelector("td")?.textContent === label)!;

describe("Profile access: where a write applies", () => {
  it("says a host-scoped write changes only there", () => {
    expect(row("Containers").textContent).toContain("change on local + 1 host,");
    expect(row("Containers").textContent).toContain("view elsewhere");
  });

  it("keeps 'view and change' for a write on every host", () => {
    expect(row("Images").textContent).toContain("view and change");
    expect(row("Images").textContent).not.toContain("elsewhere");
  });

  it("does not count the local host's row as another host, nor say '+ 0'", () => {
    expect(row("Networks").textContent).toContain("change on the local host only");
    expect(row("Networks").textContent).not.toContain("+");
  });

  it("view only stays view only", () => {
    expect(row("Volumes").textContent).toContain("view only");
  });
});

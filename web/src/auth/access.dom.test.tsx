/** @vitest-environment happy-dom */
import { describe, it, expect, beforeEach, afterEach, vi } from "vitest";
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { resetAccessCache, useCanWrite } from "./access";
import { setHostId } from "../lib/host";

// Switching back to the local host stores its ROW id (>= 1), which the server
// reads as the local daemon (0). A writer on staging only must keep the
// write-gated buttons (export, downloads) there.

const myAccess = vi.hoisted(() => vi.fn());
const hosts = vi.hoisted(() => vi.fn());
vi.mock("../lib/api", () => ({ api: { myAccess, hosts } }));
vi.mock("./AuthContext", () => ({ useAuth: () => ({ user: { id: 5, username: "u", role: "user", readOnly: false } }) }));

let container: HTMLDivElement;
let root: Root;

function Probe() {
  return <span data-testid="w">{String(useCanWrite("containers"))}</span>;
}

async function renderOn(hostId: number | null) {
  setHostId(hostId);
  await act(async () => root.render(<Probe />));
  await act(async () => {});
  return container.querySelector('[data-testid="w"]')!.textContent;
}

beforeEach(() => {
  (globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
  resetAccessCache();
  myAccess.mockResolvedValue({ admin: false, readOnly: false, roles: [], sections: null, effective: [{ section: "containers", write: true, from: [], writeAllHosts: false, writeHosts: [2] }] });
  hosts.mockResolvedValue([{ id: 1, name: "local", kind: "local", address: "" }, { id: 2, name: "staging", kind: "tcp", address: "" }, { id: 3, name: "prod", kind: "tcp", address: "" }]);
  container = document.createElement("div");
  document.body.appendChild(container);
  root = createRoot(container);
});
afterEach(() => {
  act(() => root.unmount());
  container.remove();
  setHostId(null);
});

describe("useCanWrite and the host switcher", () => {
  it("allows the local host selected by its row id", async () => {
    expect(await renderOn(1)).toBe("true");
  });

  it("allows the staging host the write reaches", async () => {
    expect(await renderOn(2)).toBe("true");
  });

  it("refuses the production host it only reads", async () => {
    expect(await renderOn(3)).toBe("false");
  });
});

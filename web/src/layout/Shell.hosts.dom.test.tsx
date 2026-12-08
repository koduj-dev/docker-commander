/** @vitest-environment happy-dom */
import { describe, it, expect, beforeEach, afterEach, vi } from "vitest";
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { MemoryRouter } from "react-router-dom";
import { Shell } from "./Shell";
import { DialogProvider } from "../components/Dialog";
import { clearHostSelection, getHostId, setHostId } from "../lib/host";
import { resetHostList } from "../lib/hostList";
import { clearUserState } from "../lib/session";
import type { Host } from "../lib/types";

// The host switcher shows a fallback when nothing (or nothing usable) is
// stored: the local host, else the first enabled one. Requests with nothing
// stored go to the local host — so for an account that can't see the local
// host the switcher said "host 3" while every request went to local and was
// refused, and picking host 3 again changed nothing. The fallback is stored.

const hosts = vi.hoisted(() => vi.fn());
vi.mock("../lib/api", () => ({
  api: {
    hosts,
    version: () => Promise.resolve({ version: "test" }),
    alerts: () => Promise.resolve({ events: [], unread: 0 }),
    updateStatus: () => Promise.resolve({ updateAvailable: false }),
  },
}));
vi.mock("../auth/AuthContext", () => ({
  useAuth: () => ({ user: { id: 5, username: "u", role: "user", sections: ["containers"] }, logout: () => Promise.resolve() }),
}));

const host = (id: number, kind: string, extra: Partial<Host> = {}) => ({ id, name: `h${id}`, kind, address: "", ...extra }) as Host;

let container: HTMLDivElement;
let root: Root;
let reload: ReturnType<typeof vi.fn>;

async function renderShell() {
  await act(async () => root.render(<MemoryRouter><DialogProvider><Shell><div /></Shell></DialogProvider></MemoryRouter>));
  await act(async () => {});
}

beforeEach(() => {
  (globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
  clearHostSelection();
  resetHostList();
  reload = vi.fn();
  Object.defineProperty(window, "location", { configurable: true, value: { ...window.location, reload } });
  container = document.createElement("div");
  document.body.appendChild(container);
  root = createRoot(container);
});
afterEach(() => { act(() => root.unmount()); container.remove(); vi.clearAllMocks(); });

describe("host switcher fallback", () => {
  it("stores the host it shows when the account can't see the local host", async () => {
    hosts.mockResolvedValue([host(3, "tcp"), host(4, "ssh")]);
    await renderShell();
    expect((container.querySelector("select") as HTMLSelectElement).value).toBe("3");
    expect(getHostId()).toBe(3);
    expect(reload).toHaveBeenCalledTimes(1);
  });

  it("does the same with a single remote host (no switcher shown)", async () => {
    hosts.mockResolvedValue([host(3, "tcp")]);
    await renderShell();
    expect(getHostId()).toBe(3);
    expect(reload).toHaveBeenCalledTimes(1);
  });

  it("replaces a stored host that is now disabled", async () => {
    setHostId(4);
    hosts.mockResolvedValue([host(1, "local"), host(4, "tcp", { disabled: true })]);
    await renderShell();
    expect(getHostId()).toBe(1);
    expect(reload).toHaveBeenCalledTimes(1);
  });

  it("leaves the selection alone when it already matches", async () => {
    hosts.mockResolvedValue([host(1, "local"), host(3, "tcp")]);
    await renderShell(); // nothing stored: requests go to local, the switcher shows local
    expect(getHostId()).toBeNull();
    setHostId(3);
    act(() => root.unmount());
    root = createRoot(container);
    await renderShell();
    expect(getHostId()).toBe(3);
    expect(reload).not.toHaveBeenCalled();
  });
});

// The host list can land after the session ended (signed out, or the 401 that
// ends it) or after the sidebar unmounted: it must not store a host or reload.
describe("a late host list", () => {
  function pendingHosts() {
    let resolve: (hs: Host[]) => void = () => {};
    hosts.mockReturnValue(new Promise<Host[]>((r) => { resolve = r; }));
    return (hs: Host[]) => resolve(hs);
  }

  it("is ignored after the session ended", async () => {
    const land = pendingHosts();
    await renderShell();
    clearUserState();
    await act(async () => land([host(3, "tcp"), host(4, "tcp")]));
    expect(getHostId()).toBeNull();
    expect(localStorage.getItem("dc.host")).toBeNull();
    expect(reload).not.toHaveBeenCalled();
  });

  it("is ignored after unmount", async () => {
    const land = pendingHosts();
    await renderShell();
    act(() => root.unmount());
    await act(async () => land([host(3, "tcp"), host(4, "tcp")]));
    expect(getHostId()).toBeNull();
    expect(reload).not.toHaveBeenCalled();
    root = createRoot(container); // afterEach unmounts again
  });
});

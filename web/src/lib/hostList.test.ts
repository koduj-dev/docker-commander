/** @vitest-environment happy-dom */
import { describe, it, expect, vi, beforeEach } from "vitest";
import { loadHosts, resetHostList } from "./hostList";
import { clearUserState } from "./session";

// The sidebar's host list is cached per person and never kept when it failed.

const hosts = vi.hoisted(() => vi.fn());
vi.mock("./api", () => ({ api: { hosts, alerts: vi.fn() } }));
vi.mock("./prefs", () => ({ clearPrefs: vi.fn() }));
vi.mock("./portscanCache", () => ({ clearScans: vi.fn() }));
vi.mock("../auth/access", () => ({ resetAccessCache: vi.fn() }));

beforeEach(() => { resetHostList(); hosts.mockReset(); });

describe("loadHosts", () => {
  it("asks once while it has an answer", async () => {
    hosts.mockResolvedValue([{ id: 3, name: "a-host" }]);
    await loadHosts();
    await loadHosts();
    expect(hosts).toHaveBeenCalledTimes(1);
  });

  it("forgets the previous person's hosts at sign-out", async () => {
    hosts.mockResolvedValueOnce([{ id: 3, name: "a-host" }]).mockResolvedValueOnce([{ id: 4, name: "b-host" }]);
    expect((await loadHosts())[0].name).toBe("a-host");
    clearUserState();
    expect((await loadHosts())[0].name).toBe("b-host");
  });

  it("does not keep a failed fetch", async () => {
    hosts.mockRejectedValueOnce(new Error("network down")).mockResolvedValueOnce([{ id: 3, name: "a-host" }]);
    expect(await loadHosts()).toEqual([]);
    expect((await loadHosts())[0].name).toBe("a-host");
    expect(hosts).toHaveBeenCalledTimes(2);
  });
});

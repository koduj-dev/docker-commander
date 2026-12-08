import { describe, it, expect, vi } from "vitest";
import type { MyAccess } from "../lib/types";

vi.mock("../lib/api", () => ({ api: {} }));
vi.mock("./AuthContext", () => ({ useAuth: () => ({ user: null }) }));
const { canWrite, canWriteAllHosts, grantWritesHost, localHostIds, remoteWriteHosts } = await import("./access");

const user = { role: "user", readOnly: false };
const access = (grants: { section: string; write: boolean }[], readOnly = false): MyAccess =>
  ({ admin: false, readOnly, roles: [], sections: null, effective: grants.map((g) => ({ ...g, from: [] })) });

// canWrite decides whether to offer a raw download (export, file download,
// image save). Those need write; offering one that the server refuses opens a
// bare 403 page instead of a file.
describe("canWrite", () => {
  it("is true for an admin, whatever the grants say", () => {
    expect(canWrite({ role: "admin", readOnly: false }, null, "containers")).toBe(true);
  });

  it("is false for a read-only account, even with a write grant", () => {
    expect(canWrite({ role: "user", readOnly: true }, access([{ section: "containers", write: true }]), "containers")).toBe(false);
  });

  it("follows the section's write grant", () => {
    const a = access([{ section: "containers", write: true }, { section: "images", write: false }]);
    expect(canWrite(user, a, "containers")).toBe(true);
    expect(canWrite(user, a, "images")).toBe(false);
    expect(canWrite(user, a, "volumes")).toBe(false);
  });

  it("is false until access is known", () => {
    expect(canWrite(user, null, "containers")).toBe(false);
  });

  it("is false when the server reports the account read-only", () => {
    expect(canWrite(user, access([{ section: "containers", write: true }], true), "containers")).toBe(false);
  });
});

type G = { section: string; write: boolean; writeAllHosts?: boolean; writeHosts?: number[] };
const scoped = (grants: G[]): MyAccess =>
  ({ admin: false, readOnly: false, roles: [], sections: null, effective: grants.map((g) => ({ ...g, from: [] })) });

// Write is per host: a role can let you change things on staging (host 2) and
// only look on production (host 3). A bare `write` used to be read as
// "everywhere", so the staging-only writer was offered controls the server
// refused on production.
describe("canWrite per host", () => {
  const a = scoped([{ section: "containers", write: true, writeAllHosts: false, writeHosts: [2] }]);

  it("allows the hosts the write reaches, and the local daemon", () => {
    expect(canWrite(user, a, "containers", 2)).toBe(true);
    expect(canWrite(user, a, "containers", 0)).toBe(true);
  });

  it("refuses a host the grant only reads", () => {
    expect(canWrite(user, a, "containers", 3)).toBe(false);
  });

  it("allows every host when the write is unscoped", () => {
    expect(canWrite(user, scoped([{ section: "containers", write: true, writeAllHosts: true }]), "containers", 3)).toBe(true);
  });

  it("never allows anything without write", () => {
    expect(grantWritesHost({ section: "containers", write: false, from: [], writeAllHosts: true }, 0)).toBe(false);
  });
});

// Instance-wide records (alert rules, parse rules, templates, registries,
// adding a host) need the section's write on EVERY host, like the server's
// instanceWideWrite gate.
describe("canWriteAllHosts", () => {
  it("is true only for an unscoped write", () => {
    expect(canWriteAllHosts(user, scoped([{ section: "registries", write: true, writeAllHosts: true }]), "registries")).toBe(true);
    expect(canWriteAllHosts(user, scoped([{ section: "registries", write: true, writeAllHosts: false, writeHosts: [2, 3] }]), "registries")).toBe(false);
    expect(canWriteAllHosts(user, scoped([{ section: "registries", write: false, writeAllHosts: true }]), "registries")).toBe(false);
    expect(canWriteAllHosts(user, scoped([]), "registries")).toBe(false);
  });

  it("is true for an admin and false for a read-only account", () => {
    expect(canWriteAllHosts({ role: "admin", readOnly: false }, null, "registries")).toBe(true);
    expect(canWriteAllHosts({ role: "user", readOnly: true }, null, "registries")).toBe(false);
  });

  it("is unknown (null) until access has loaded, so nothing is disabled early", () => {
    expect(canWriteAllHosts(user, null, "registries")).toBeNull();
  });
});

// The host switcher stores the local host's ROW id (>= 1); the server treats it
// as 0. A staging-only writer who switched back to local lost the download
// buttons because that id wasn't in writeHosts.
describe("the local host by its row id", () => {
  const local = localHostIds([{ id: 1, kind: "local" }, { id: 2, kind: "tcp" }, { id: 3, kind: "ssh" }]);
  const a = scoped([{ section: "containers", write: true, writeAllHosts: false, writeHosts: [2] }]);

  it("finds the local rows", () => {
    expect(local).toEqual([1]);
  });

  it("counts as the local daemon, where any write applies", () => {
    expect(canWrite(user, a, "containers", 1, local)).toBe(true);
    expect(canWrite(user, a, "containers", 3, local)).toBe(false);
  });

  it("is not one more host in the reach count", () => {
    expect(remoteWriteHosts({ section: "x", write: true, from: [], writeHosts: [1, 2] }, local)).toEqual([2]);
  });
});

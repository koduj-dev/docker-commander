import { useEffect, useState } from "react";
import { api } from "../lib/api";
import { hostIdOrZero } from "../lib/host";
import type { EffectiveGrant, Host, MyAccess, User } from "../lib/types";
import { useAuth } from "./AuthContext";

// localHostIds are the ids of the local daemon's host row(s). The server
// normalises those to 0 (Store.NormalizeHostID), but the host switcher stores
// the row id, which is >= 1: without this, switching back to the local host
// read as a remote host the grant doesn't list.
export function localHostIds(hosts: Pick<Host, "id" | "kind">[]): number[] {
  return hosts.filter((h) => h.kind === "local").map((h) => h.id);
}

// normalizeHostId maps the local host's row id to 0, like the server does.
export function normalizeHostId(hostId: number, localIds: number[]): number {
  return localIds.includes(hostId) ? 0 : hostId;
}

// remoteWriteHosts are the hosts beyond the local daemon a grant writes on:
// writeHosts without any local row id (the local daemon is always writable
// and counted on its own).
export function remoteWriteHosts(g: EffectiveGrant, localIds: number[]): number[] {
  return (g.writeHosts ?? []).filter((id) => id !== 0 && !localIds.includes(id));
}

// grantWritesHost mirrors the server's Grant.CanWriteHost: write applies on
// every host the grant reaches (writeAllHosts) or only on writeHosts — and
// always on the local daemon (0), which is in every scope.
export function grantWritesHost(g: EffectiveGrant, hostId: number): boolean {
  return g.write && (hostId === 0 || !!g.writeAllHosts || (g.writeHosts ?? []).includes(hostId));
}

type Who = Pick<User, "role" | "readOnly"> | null;

function grantsFor(user: Who, access: MyAccess | null, section: string): EffectiveGrant[] | null {
  if (!user || user.readOnly || !access || access.readOnly) return null;
  return (access.effective ?? []).filter((g) => g.section === section);
}

// canWrite says whether the signed-in account may write to a section on a host
// (by default the host being viewed). The server is the gate; this only decides
// whether to offer a control that would otherwise end in a refusal.
//
// Write is per host: a role can let you change things on staging and only look
// on production. A bare `write` used to be read as "everywhere", so a
// staging-only writer was offered downloads the server then refused on
// production.
//
// Used for raw downloads (export, file and folder downloads, image save): they
// need write, and a download link the server refuses opens a bare 403 page
// instead of a file. Unknown access counts as no: the control appears once it is
// known, rather than appearing and failing.
export function canWrite(user: Who, access: MyAccess | null, section: string, hostId: number = hostIdOrZero(), localIds: number[] = []): boolean {
  if (user?.role === "admin") return true;
  const h = normalizeHostId(hostId, localIds);
  return (grantsFor(user, access, section) ?? []).some((g) => grantWritesHost(g, h));
}

// canWriteAllHosts says whether the account may change a record that has no
// host and so applies to every host: alert rules, log parse rules, project
// templates, service blocks, compose fragments, registries, and adding a host.
// The server requires the section's write on every host for those
// (instanceWideWrite in internal/api/access_middleware.go). Returns null while
// access is unknown, so a caller can tell "not yet" from "no".
export function canWriteAllHosts(user: Who, access: MyAccess | null, section: string): boolean | null {
  if (!user) return false;
  if (user.role === "admin") return true;
  if (user.readOnly) return false;
  if (!access) return null;
  const gs = grantsFor(user, access, section);
  return !!gs && gs.some((g) => g.write && !!g.writeAllHosts);
}

// One fetch per account: every download button on a page asks. The host list
// comes with it, for the local host's row id (see localHostIds).
type Loaded = { access: MyAccess; localIds: number[] };
let cache: { userId: number; access: Promise<Loaded> } | null = null;

// resetAccessCache forgets the account's access, at logout (clearUserState).
export function resetAccessCache(): void {
  cache = null;
}

// useMyAccess is the signed-in account's access, fetched once per account;
// null until it is known (and always null for an admin, who needs none).
function useMyAccess(): Loaded | null {
  // Tolerates a missing provider (embedded components in tests): no user.
  const user = useAuth()?.user ?? null;
  const [access, setAccess] = useState<Loaded | null>(null);
  const userId = user?.id;
  const admin = user?.role === "admin";

  useEffect(() => {
    if (userId == null || admin) return;
    if (!cache || cache.userId !== userId) {
      // A host list that can't be read only loses the local-row mapping; the
      // access itself is what decides.
      let hostsFailed = false;
      const hosts = api.hosts().catch((e) => {
        // A 403 is an answer (no section shows hosts to this account) and may
        // stay cached; anything else is a blip, and caching [] for it would
        // read the local host's row as a remote one for the whole session.
        if ((e as { status?: number } | null)?.status !== 403) hostsFailed = true;
        return [] as Host[];
      });
      const access = Promise.all([api.myAccess(), hosts])
        .then(([a, hs]) => ({ access: a, localIds: localHostIds(hs) }));
      access.then(() => {
        if (hostsFailed && cache?.access === access) cache = null;
      }, () => {});
      cache = { userId, access };
      // A failed fetch is not cached, or one network blip would hide the
      // buttons until the next sign-in.
      access.catch(() => {
        if (cache?.access === access) cache = null;
      });
    }
    let live = true;
    cache.access.then((a) => live && setAccess(a)).catch(() => {});
    return () => {
      live = false;
    };
  }, [userId, admin]);

  return access;
}

// useCanWrite: canWrite on the host being viewed.
export function useCanWrite(section: string): boolean {
  // Tolerates a missing provider (embedded components in tests): no user.
  const user = useAuth()?.user ?? null;
  const loaded = useMyAccess();
  return canWrite(user, loaded?.access ?? null, section, hostIdOrZero(), loaded?.localIds);
}

// useCanWriteAllHosts: canWriteAllHosts for the signed-in account. Pages use it
// to disable the "New …" action of an instance-wide record and say why, only
// once access is known to be missing (null means not known yet).
export function useCanWriteAllHosts(section: string): boolean | null {
  // Tolerates a missing provider (embedded components in tests): no user.
  const user = useAuth()?.user ?? null;
  return canWriteAllHosts(user, useMyAccess()?.access ?? null, section);
}

// useCanWriteOn: canWrite on a given host, or null while access is unknown —
// for warning BEFORE a submit the server would refuse, without warning while
// the answer is still loading.
export function useCanWriteOn(section: string, hostId: number): boolean | null {
  // Tolerates a missing provider (embedded components in tests): no user.
  const user = useAuth()?.user ?? null;
  const loaded = useMyAccess();
  if (!user) return false;
  if (user.role === "admin") return true;
  if (!loaded && !user.readOnly) return null;
  return canWrite(user, loaded?.access ?? null, section, hostId, loaded?.localIds);
}

import { useEffect, useState } from "react";
import { api } from "../lib/api";
import { hostIdOrZero } from "../lib/host";
import type { EffectiveGrant, MyAccess, User } from "../lib/types";
import { useAuth } from "./AuthContext";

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
export function canWrite(user: Who, access: MyAccess | null, section: string, hostId: number = hostIdOrZero()): boolean {
  if (user?.role === "admin") return true;
  return (grantsFor(user, access, section) ?? []).some((g) => grantWritesHost(g, hostId));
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

// One fetch per account: every download button on a page asks.
let cache: { userId: number; access: Promise<MyAccess> } | null = null;

// resetAccessCache forgets the account's access, at logout (clearUserState).
export function resetAccessCache(): void {
  cache = null;
}

// useMyAccess is the signed-in account's access, fetched once per account;
// null until it is known (and always null for an admin, who needs none).
function useMyAccess(): MyAccess | null {
  const { user } = useAuth();
  const [access, setAccess] = useState<MyAccess | null>(null);
  const userId = user?.id;
  const admin = user?.role === "admin";

  useEffect(() => {
    if (userId == null || admin) return;
    if (!cache || cache.userId !== userId) {
      const access = api.myAccess();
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
  const { user } = useAuth();
  return canWrite(user, useMyAccess(), section);
}

// useCanWriteAllHosts: canWriteAllHosts for the signed-in account. Pages use it
// to disable the "New …" action of an instance-wide record and say why, only
// once access is known to be missing (null means not known yet).
export function useCanWriteAllHosts(section: string): boolean | null {
  const { user } = useAuth();
  return canWriteAllHosts(user, useMyAccess(), section);
}

// useCanWriteOn: canWrite on a given host, or null while access is unknown —
// for warning BEFORE a submit the server would refuse, without warning while
// the answer is still loading.
export function useCanWriteOn(section: string, hostId: number): boolean | null {
  const { user } = useAuth();
  const access = useMyAccess();
  if (!user) return false;
  if (user.role === "admin") return true;
  if (!access && !user.readOnly) return null;
  return canWrite(user, access, section, hostId);
}

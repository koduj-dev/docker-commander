import { api } from "./api";
import { getHostId, setHostId } from "./host";
import type { Host } from "./types";

// loadHosts memoises the host list so the switcher and the per-page badge don't
// each refetch it. It is per person: clearUserState resets it, so the next one
// to sign in on this tab doesn't see the previous one's hosts. A failed fetch
// isn't kept — the next caller asks again instead of seeing no hosts all
// session.
let hostsPromise: Promise<Host[]> | null = null;

export function loadHosts(): Promise<Host[]> {
  if (!hostsPromise) {
    const p: Promise<Host[]> = api.hosts().catch(() => {
      if (hostsPromise === p) hostsPromise = null;
      return [] as Host[];
    });
    hostsPromise = p;
  }
  return hostsPromise;
}

// generation counts the resets (one per sign-out or ended session). A caller
// notes it before loadHosts and compares after: a host list that arrives for a
// session that has since ended must not change the host selection.
let generation = 0;

export function resetHostList(): void {
  hostsPromise = null;
  generation++;
}

export function hostListGeneration(): number {
  return generation;
}

// activeHostId resolves the currently selected host among the enabled ones: the
// explicit choice (if still enabled), else the local host, else the first.
export function activeHostId(hosts: Host[]): number | undefined {
  const enabled = hosts.filter((h) => !h.disabled);
  const stored = getHostId();
  return enabled.find((h) => h.id === stored)?.id ?? enabled.find((h) => h.kind === "local")?.id ?? enabled[0]?.id;
}

// syncHostSelection makes the host requests go to the host the switcher shows.
// With nothing stored, requests go to the local host (no host parameter); when
// the switcher falls back to another host — the local one isn't visible to this
// account, or the stored one is gone or disabled — that host is stored. Returns
// true when it changed the selection, so the caller re-binds every page to it.
export function syncHostSelection(hosts: Host[]): boolean {
  const shown = activeHostId(hosts);
  if (shown === undefined) return false;
  const stored = getHostId();
  if (stored === shown) return false;
  if (stored == null && hosts.find((h) => h.id === shown)?.kind === "local") return false;
  setHostId(shown);
  return true;
}

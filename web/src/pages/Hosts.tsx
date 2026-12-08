import { useCallback, useEffect, useState } from "react";
import { Plus, Trash2, Server, CheckCircle2, XCircle, Loader2, ShieldAlert, ShieldCheck, KeyRound, Info, Power, PowerOff, Pencil, Save, X, Ban } from "lucide-react";
import clsx from "clsx";
import { api } from "../lib/api";
import type { Host, HostConnectionEdit } from "../lib/types";
import { useAuth } from "../auth/AuthContext";
import { useCanWriteAllHosts } from "../auth/access";
import { PageHeader } from "../layout/Shell";
import { EmptyState, Spinner } from "../components/ui";
import { HostDetailModal } from "../components/HostDetailModal";
import { useDialogs } from "../components/Dialog";
import { errorMessage } from "../lib/errors";

type TestResult = {
  ok: boolean;
  text: string;
  untrusted?: boolean;
  mismatch?: boolean;
  fingerprint?: string;
  keyType?: string;
};
type TestState = TestResult | "loading" | undefined;

export function Hosts() {
  const [hosts, setHosts] = useState<Host[] | null>(null);
  const [tests, setTests] = useState<Record<number, TestState>>({});
  const [trusting, setTrusting] = useState<Record<number, boolean>>({});
  const [showForm, setShowForm] = useState(false);
  const [detail, setDetail] = useState<Host | null>(null);
  const [editing, setEditing] = useState<Host | null>(null);
  const dialogs = useDialogs();
  const { user } = useAuth();
  // Connection edits are admin-only on the server (repointing a host moves
  // every project and deploy secret on it); adding a host needs Hosts write on
  // every host (instance-wide). Offer neither where it would only be refused.
  const isAdmin = user?.role === "admin";
  const addBlocked = useCanWriteAllHosts("hosts") === false;

  const load = useCallback(() => {
    api.hosts().then(setHosts).catch(() => setHosts([]));
  }, []);
  useEffect(() => {
    load();
    // Poll so the reachability badge tracks the monitor (it probes every ~30s).
    const t = setInterval(load, 15000);
    return () => clearInterval(t);
  }, [load]);

  const test = async (id: number) => {
    setTests((t) => ({ ...t, [id]: "loading" }));
    try {
      const r = await api.testHost(id);
      setTests((t) => ({
        ...t,
        [id]: {
          ok: r.ok,
          text: r.ok ? `OK · Docker ${r.serverVersion} · ${r.containersRunning} running` : (r.error ?? "unreachable"),
          untrusted: r.untrusted,
          mismatch: r.mismatch,
          fingerprint: r.fingerprint,
          keyType: r.keyType,
        },
      }));
    } catch {
      setTests((t) => ({ ...t, [id]: { ok: false, text: "request failed" } }));
    }
  };

  const trust = async (id: number, fingerprint?: string) => {
    setTrusting((t) => ({ ...t, [id]: true }));
    try {
      const r = await api.trustHost(id, fingerprint);
      if (r.ok) {
        await test(id); // re-test now that the key is pinned
      } else {
        setTests((t) => ({ ...t, [id]: { ok: false, text: r.error ?? "could not trust host", mismatch: r.mismatch, fingerprint: r.fingerprint } }));
      }
    } catch {
      setTests((t) => ({ ...t, [id]: { ok: false, text: "trust request failed" } }));
    } finally {
      setTrusting((t) => ({ ...t, [id]: false }));
    }
  };

  const del = async (h: Host) => {
    if (!(await dialogs.confirm({ title: "Delete host", message: <>Remove the host <code className="font-mono text-text">{h.name}</code>? (Its containers aren't touched — only this connection.)</>, danger: true, confirmLabel: "Delete" }))) return;
    try {
      await api.deleteHost(h.id);
    } catch (e) {
      await dialogs.alert({ title: "Could not delete the host", message: errorMessage(e) });
    }
    load();
  };

  const toggleDisabled = async (h: Host) => {
    try {
      await api.setHostDisabled(h.id, !h.disabled);
    } catch (e) {
      dialogs.alert({ title: "Could not change host state", message: e instanceof Error ? e.message : "request failed" });
    } finally {
      load();
    }
  };

  if (!hosts) return (<><PageHeader title="Hosts" /><div className="p-6 flex items-center gap-2 text-muted"><Spinner /> Loading…</div></>);

  return (
    <>
      <PageHeader title="Hosts" actions={<button className="btn-primary disabled:opacity-40" disabled={addBlocked} title={addBlocked ? 'Adding a host affects every host, so it needs write access to "Hosts" on every host.' : undefined} onClick={() => setShowForm((v) => !v)}><Plus className="h-4 w-4" /> Add host</button>} />
      <div className="p-6 space-y-4">
        {showForm && <HostForm onDone={() => { setShowForm(false); load(); }} />}
        {hosts.length === 0 ? (
          <EmptyState title="No hosts" />
        ) : (
          <div className="grid grid-cols-1 md:grid-cols-2 gap-4">
            {hosts.map((h) => {
              const t = tests[h.id];
              return (
                <div key={h.id} className="card p-4">
                  <div className="flex items-start justify-between">
                    <div className="min-w-0">
                      <div className="flex items-center gap-2 font-medium">
                        <Server className={`h-4 w-4 ${h.disabled ? "text-muted" : "text-accent"}`} /> {h.name}
                        <span className="text-xs bg-panel2 rounded-sm px-1.5 py-0.5 text-muted">{h.kind}</span>
                        {h.disabled && <span className="text-xs bg-warn/15 text-warn rounded-sm px-1.5 py-0.5">disabled</span>}
                        {h.quarantine && (
                          <span className="text-xs bg-danger/15 text-danger rounded-sm px-1.5 py-0.5 flex items-center gap-1" title="Nothing connects to this host until its connection settings are fixed">
                            <Ban className="h-3 w-3" /> quarantined
                          </span>
                        )}
                        {!h.disabled && !h.quarantine && h.reachable === false && (
                          <span className="text-xs bg-danger/15 text-danger rounded-sm px-1.5 py-0.5 flex items-center gap-1" title={h.unreachableSince ? `unreachable since ${new Date(h.unreachableSince).toLocaleString()}` : "the monitor can't reach this host's Docker daemon"}>
                            <span className="h-1.5 w-1.5 rounded-full bg-danger inline-block" /> unreachable
                          </span>
                        )}
                      </div>
                      <div className="text-xs text-muted font-mono mt-1 break-all">{h.address || "(local socket)"}</div>
                    </div>
                    <div className="flex items-center gap-1">
                      <button className="btn-ghost px-2 py-1 text-xs" title="Host detail" onClick={() => setDetail(h)}><Info className="h-4 w-4" /></button>
                      <button className="btn-ghost px-2 py-1 text-xs" onClick={() => test(h.id)}>Test</button>
                      {h.kind !== "local" && (
                        <button className="btn-ghost px-2 py-1" title={h.disabled ? "Enable monitoring" : "Disable — the monitor ignores this host (no events/stats)"} onClick={() => toggleDisabled(h)}>
                          {h.disabled ? <Power className="h-4 w-4 text-ok" /> : <PowerOff className="h-4 w-4" />}
                        </button>
                      )}
                      {isAdmin && h.kind === "tcp" && (
                        <button className="btn-ghost px-2 py-1" title="Edit connection (address and TLS)" onClick={() => setEditing(h)}><Pencil className="h-4 w-4" /></button>
                      )}
                      {h.kind !== "local" && (
                        <button className="btn-ghost px-2 py-1 text-danger" title="Delete" onClick={() => del(h)}><Trash2 className="h-4 w-4" /></button>
                      )}
                    </div>
                  </div>
                  {h.quarantine && (
                    <div className="mt-3 rounded-md border border-danger/40 bg-danger/10 p-2.5 text-xs space-y-1" role="alert">
                      <div className="flex items-center gap-1.5 text-danger font-medium"><ShieldAlert className="h-3.5 w-3.5" /> Quarantined — nothing connects to this host</div>
                      <div className="text-muted break-words">{h.quarantine}</div>
                      <div className="text-muted">
                        {isAdmin && h.kind === "tcp"
                          ? <>Fix it with <button className="underline text-text" onClick={() => setEditing(h)}>Edit connection</button>.</>
                          : "An admin lifts it by fixing the host's connection settings."}
                      </div>
                    </div>
                  )}
                  <HostAlertEmail host={h} onSaved={load} />
                  {t === "loading" ? (
                    <div className="mt-3 text-xs flex items-center gap-1.5 text-muted">
                      <Loader2 className="h-3.5 w-3.5 animate-spin" /> Testing…
                    </div>
                  ) : t ? (
                    <div className="mt-3 space-y-2">
                      {/* Untrusted SSH host key: show fingerprint + an explicit trust action (TOFU). */}
                      {t.untrusted ? (
                        <div className="rounded-md border border-warn/40 bg-warn/10 p-2.5 text-xs space-y-2">
                          <div className="flex items-center gap-1.5 text-warn font-medium">
                            <ShieldAlert className="h-3.5 w-3.5" /> Host key not trusted yet
                          </div>
                          <div className="text-muted">Verify this fingerprint out-of-band before trusting:</div>
                          <code className="block break-all bg-panel2 rounded-sm px-2 py-1 text-text">
                            {t.keyType} {t.fingerprint}
                          </code>
                          <button
                            className="btn-primary px-2.5 py-1 text-xs"
                            disabled={trusting[h.id]}
                            onClick={() => trust(h.id, t.fingerprint)}
                          >
                            {trusting[h.id] ? <Loader2 className="h-3.5 w-3.5 animate-spin" /> : <ShieldCheck className="h-3.5 w-3.5" />}
                            {trusting[h.id] ? "Trusting…" : "Trust this host"}
                          </button>
                        </div>
                      ) : t.mismatch ? (
                        <div className="rounded-md border border-danger/50 bg-danger/10 p-2.5 text-xs space-y-2">
                          <div className="flex items-center gap-1.5 text-danger font-medium">
                            <ShieldAlert className="h-3.5 w-3.5" /> Host key CHANGED — possible MITM
                          </div>
                          <div className="text-muted">{t.text}</div>
                          {t.fingerprint && (
                            <code className="block break-all bg-panel2 rounded-sm px-2 py-1 text-text">{t.fingerprint}</code>
                          )}
                          <button
                            className="btn-ghost px-2.5 py-1 text-xs text-danger border border-danger/40"
                            disabled={trusting[h.id]}
                            onClick={() => trust(h.id, t.fingerprint)}
                            title="Only do this if you changed the host deliberately"
                          >
                            <KeyRound className="h-3.5 w-3.5" /> Re-trust new key
                          </button>
                        </div>
                      ) : (
                        <div className={clsx("text-xs flex items-center gap-1.5", t.ok ? "text-ok" : "text-danger")}>
                          {t.ok ? <CheckCircle2 className="h-3.5 w-3.5" /> : <XCircle className="h-3.5 w-3.5" />}
                          {t.text}
                        </div>
                      )}
                    </div>
                  ) : null}
                </div>
              );
            })}
          </div>
        )}
        <p className="text-xs text-muted">
          <strong>SSH hosts</strong> use the address <code>user@host[:port]</code> and authenticate with the
          server's SSH agent or <code>~/.ssh</code> keys (no keys are stored here). The daemon's <strong>host key</strong>
          is verified against <code>~/.ssh/known_hosts</code> or a key you explicitly trust on first connect; a changed
          key is refused as a possible MITM. <strong>TCP</strong> hosts use <code>tcp://host:2376</code> with optional TLS material.
        </p>
      </div>
      {detail && <HostDetailModal host={detail} onClose={() => setDetail(null)} />}
      {editing && <EditConnectionModal host={editing} onClose={() => setEditing(null)} onSaved={load} />}
    </>
  );
}

// HostAlertEmail is an inline editor for a host's per-host alert recipient.
function HostAlertEmail({ host, onSaved }: { host: Host; onSaved: () => void }) {
  const [value, setValue] = useState(host.alertEmail ?? "");
  const [busy, setBusy] = useState(false);
  const [err, setErr] = useState("");
  const dirty = value !== (host.alertEmail ?? "");
  const save = async () => {
    setBusy(true); setErr("");
    try { await api.updateHostAlertEmail(host.id, value.trim()); onSaved(); }
    catch (e) { setErr(errorMessage(e, "could not save")); }
    finally { setBusy(false); }
  };
  return (
    <div className="mt-3 flex items-center gap-2">
      <label className="text-[11px] text-muted shrink-0">Alert email</label>
      <input
        className="input py-1 text-xs"
        value={value}
        onChange={(e) => setValue(e.target.value)}
        placeholder="(use global SMTP recipient)"
      />
      {dirty && <button className="btn-primary px-2 py-1 text-xs" disabled={busy} onClick={save}>{busy ? "…" : "Save"}</button>}
      {err && <span className="text-xs text-danger" role="alert">{err}</span>}
    </div>
  );
}

// shownAddressIsReal says whether the address the host list shows is the stored
// one. The list redacts what may be a secret (a user:password, a query string)
// and says so with addressRedacted; a dropped user@ leaves no trace in the
// address itself. A redacted address is not offered as the starting value, and
// whatever the admin types is sent — even the shown address, which is then a
// correction, not "unchanged". The markers are checked too, for a server
// that doesn't send the flag.
export function shownAddressIsReal(host: Pick<Host, "address" | "addressRedacted">): boolean {
  return !host.addressRedacted && !host.address.includes("<redacted>") && !host.address.includes("?…");
}

// connectionEdit builds the PATCH body: only what the admin actually changed.
// An unchanged address and an empty TLS field are left out, so they keep their
// stored value (the server never sends TLS material back to prefill).
export function connectionEdit(shown: string, address: string, tls: { tlsCa: string; tlsCert: string; tlsKey: string }): HostConnectionEdit {
  const edit: HostConnectionEdit = {};
  const a = address.trim();
  if (a !== "" && a !== shown) edit.address = a;
  if (tls.tlsCa.trim()) edit.tlsCa = tls.tlsCa;
  if (tls.tlsCert.trim()) edit.tlsCert = tls.tlsCert;
  if (tls.tlsKey.trim()) edit.tlsKey = tls.tlsKey;
  return edit;
}

// EditConnectionModal changes a tcp host's address and TLS material (admin).
// The server validates everything in one transaction and answers whether the
// edit lifted a quarantine; a refusal is shown in place, with what was typed
// kept for another try.
function EditConnectionModal({ host, onClose, onSaved }: { host: Host; onClose: () => void; onSaved: () => void }) {
  const shownReal = shownAddressIsReal(host);
  const [address, setAddress] = useState(shownReal ? host.address : "");
  const [tlsCa, setTlsCa] = useState("");
  const [tlsCert, setTlsCert] = useState("");
  const [tlsKey, setTlsKey] = useState("");
  const [busy, setBusy] = useState(false);
  const [err, setErr] = useState("");
  // After a save that did not lift the quarantine: the reason still in force.
  const [still, setStill] = useState("");

  const edit = connectionEdit(shownReal ? host.address : "", address, { tlsCa, tlsCert, tlsKey });
  const nothing = Object.keys(edit).length === 0;

  const submit = async (e: React.FormEvent) => {
    e.preventDefault();
    if (nothing) return;
    setBusy(true); setErr(""); setStill("");
    try {
      const r = await api.updateHostConnection(host.id, edit);
      onSaved();
      if (r.quarantine) setStill(r.quarantine);
      else onClose();
    } catch (e2) {
      setErr(errorMessage(e2, "could not save the connection"));
    } finally {
      setBusy(false);
    }
  };

  return (
    <div className="fixed inset-0 z-[55] bg-black/60 grid place-items-center p-6" onClick={onClose}>
      <form className="card w-full max-w-3xl flex flex-col max-h-[88vh]" onClick={(e) => e.stopPropagation()} onSubmit={submit}>
        <div className="flex items-center gap-3 p-4 border-b border-border">
          <Pencil className="h-4 w-4 text-accent" /><div className="font-medium">Edit connection — {host.name}</div>
          <button type="button" className="btn-ghost px-2 py-1.5 ml-auto" onClick={onClose} aria-label="Close"><X className="h-4 w-4" /></button>
        </div>
        <div className="p-4 space-y-3 overflow-y-auto">
          {host.quarantine && (
            <div className="rounded-md border border-danger/40 bg-danger/10 p-2.5 text-xs text-muted">
              <span className="text-danger font-medium">Quarantined: </span>{host.quarantine}
            </div>
          )}
          <div>
            <label className="label" htmlFor="conn-address">Address</label>
            <input id="conn-address" className="input font-mono" value={address} onChange={(e) => setAddress(e.target.value)} placeholder={shownReal ? "tcp://host:2376" : "the stored address is hidden — type the full new one, or leave empty to keep it"} />
            <p className="text-[11px] text-muted mt-1">
              <code>tcp://host:port</code> or <code>unix:///path/to.sock</code>. No user, password or query string.
            </p>
          </div>
          <div className="grid grid-cols-1 md:grid-cols-3 gap-3">
            {([["conn-ca", "CA cert", tlsCa, setTlsCa], ["conn-cert", "Client cert", tlsCert, setTlsCert], ["conn-key", "Client key", tlsKey, setTlsKey]] as const).map(([id, lbl, val, set]) => (
              <div key={id}>
                <label className="label" htmlFor={id}>{lbl} (PEM)</label>
                <textarea id={id} className="input font-mono text-[10px] h-28" value={val} onChange={(e) => set(e.target.value)} placeholder="empty = keep the current one" />
              </div>
            ))}
          </div>
          <p className="text-[11px] text-muted">
            Stored TLS material is never shown. The client certificate and key go together. Every project
            on this host deploys to the new address from now on.
          </p>
          {err && <p className="text-sm text-danger whitespace-pre-line" role="alert">{err}</p>}
          {still && (
            <p className="text-sm text-warn" role="status">
              Saved, but the host is still quarantined: {still}
            </p>
          )}
        </div>
        <div className="flex justify-end gap-2 p-4 border-t border-border">
          <button type="button" className="btn-ghost px-3 py-1.5 text-sm" onClick={onClose}>{still ? "Close" : "Cancel"}</button>
          <button className="btn-primary px-3 py-1.5 text-sm disabled:opacity-40" disabled={busy || nothing}>
            {busy ? <Loader2 className="h-4 w-4 animate-spin" /> : <Save className="h-4 w-4" />} Save
          </button>
        </div>
      </form>
    </div>
  );
}

function HostForm({ onDone }: { onDone: () => void }) {
  const [name, setName] = useState("");
  const [kind, setKind] = useState<"tcp" | "ssh">("ssh");
  const [address, setAddress] = useState("");
  const [tlsCa, setTlsCa] = useState("");
  const [tlsCert, setTlsCert] = useState("");
  const [tlsKey, setTlsKey] = useState("");
  const [alertEmail, setAlertEmail] = useState("");
  const [err, setErr] = useState("");
  const [busy, setBusy] = useState(false);

  const submit = async (e: React.FormEvent) => {
    e.preventDefault();
    setErr(""); setBusy(true);
    try {
      await api.createHost({ name, kind, address, tlsCa, tlsCert, tlsKey, alertEmail });
      onDone();
    } catch (e) {
      setErr(e instanceof Error ? e.message : "failed");
    } finally {
      setBusy(false);
    }
  };

  return (
    <form onSubmit={submit} className="card p-5 space-y-4">
      <div className="grid grid-cols-1 md:grid-cols-3 gap-4">
        <div>
          <label className="label">Name</label>
          <input className="input" value={name} onChange={(e) => setName(e.target.value)} required />
        </div>
        <div>
          <label className="label">Type</label>
          <select className="input" value={kind} onChange={(e) => setKind(e.target.value as "tcp" | "ssh")}>
            <option value="ssh">SSH</option>
            <option value="tcp">TCP (+TLS)</option>
          </select>
        </div>
        <div>
          <label className="label">Address</label>
          <input className="input" value={address} onChange={(e) => setAddress(e.target.value)} placeholder={kind === "ssh" ? "user@host" : "tcp://host:2376"} required />
        </div>
      </div>
      {kind === "tcp" && (
        <div className="grid grid-cols-1 md:grid-cols-3 gap-4">
          {[["CA cert", tlsCa, setTlsCa], ["Client cert", tlsCert, setTlsCert], ["Client key", tlsKey, setTlsKey]].map(([lbl, val, set]) => (
            <div key={lbl as string}>
              <label className="label">{lbl as string} (PEM, optional)</label>
              <textarea className="input font-mono text-[10px] h-20" value={val as string} onChange={(e) => (set as (s: string) => void)(e.target.value)} placeholder="-----BEGIN…" />
            </div>
          ))}
        </div>
      )}
      <div>
        <label className="label">Alert email (optional — overrides global SMTP recipient for this host)</label>
        <input className="input" value={alertEmail} onChange={(e) => setAlertEmail(e.target.value)} placeholder="ops-prod@example.com" />
      </div>
      {err && <p className="text-sm text-danger">{err}</p>}
      <div className="flex justify-end gap-2">
        <button type="button" className="btn-ghost" onClick={onDone}>Cancel</button>
        <button className="btn-primary" disabled={busy}>{busy ? "Saving…" : "Add host"}</button>
      </div>
    </form>
  );
}

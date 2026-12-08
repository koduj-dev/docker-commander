import { useCallback, useEffect, useState } from "react";
import { Trash2, KeyRound, Clock, ShieldCheck, Plug, User, Fingerprint } from "lucide-react";
import { api } from "../lib/api";
import type { AdminMCPToken, AdminOAuthClient, AdminMCPSession } from "../lib/types";
import { PageHeader } from "../layout/Shell";
import clsx from "clsx";
import { Tabs } from "../components/Tabs";
import { EmptyState, Spinner } from "../components/ui";
import { useDialogs } from "../components/Dialog";
import { errorMessage } from "../lib/errors";

// MCP Admin — a fleet-wide view of every user's MCP credentials. Unlike the
// self-service "MCP Access" page (each user sees only their own tokens/
// sessions), this lists ALL active API tokens with their owners, every
// registered OAuth client, and every live connector session, and lets an
// admin revoke/delete any of them. Admin-only: the route is gated by the
// "__admin" section on the backend.
export function MCPAdmin({ embedded = false }: { embedded?: boolean } = {}) {
  const dialogs = useDialogs();
  const [tokens, setTokens] = useState<AdminMCPToken[] | null>(null);
  const [clients, setClients] = useState<AdminOAuthClient[] | null>(null);
  const [sessions, setSessions] = useState<AdminMCPSession[] | null>(null);
  const [tab, setTab] = useState<"tokens" | "clients" | "sessions">("tokens");

  const load = useCallback(() => {
    api.mcpAdminTokens().then(setTokens).catch(() => setTokens([]));
    api.mcpAdminOAuthClients().then(setClients).catch(() => setClients([]));
    api.mcpAdminSessions().then(setSessions).catch(() => setSessions([]));
  }, []);
  useEffect(() => load(), [load]);

  const revokeToken = async (t: AdminMCPToken) => {
    if (!(await dialogs.confirm({
      title: "Revoke token",
      message: <>Revoke <code className="font-mono text-text">{t.name || `token #${t.id}`}</code> owned by <strong>{t.username}</strong>? Any tool using it loses access immediately.</>,
      danger: true,
      confirmLabel: "Revoke",
    }))) return;
    try {
      await api.mcpAdminRevokeToken(t.id);
    } catch (e) {
      await dialogs.alert({ title: "Could not revoke the token", message: errorMessage(e) });
    }
    load();
  };

  const deleteClient = async (c: AdminOAuthClient) => {
    if (!(await dialogs.confirm({
      title: "Remove OAuth client",
      message: <>Remove client <code className="font-mono text-text">{c.name || c.id}</code>? Its codes and refresh tokens are purged <strong>and any access token it already holds stops working immediately</strong>, so a tool connected through it loses access at once and must re-authorize.</>,
      danger: true,
      confirmLabel: "Remove",
    }))) return;
    try {
      await api.mcpAdminDeleteOAuthClient(c.id);
    } catch (e) {
      await dialogs.alert({ title: "Could not remove the client", message: errorMessage(e) });
    }
    load();
  };

  const revokeSession = async (sess: AdminMCPSession) => {
    if (!(await dialogs.confirm({
      title: "Revoke session",
      message: <>Revoke this <code className="font-mono text-text">{sess.clientName}</code> session owned by <strong>{sess.username}</strong>? Its access token and refresh token both stop working immediately; the client's other sessions are unaffected.</>,
      danger: true,
      confirmLabel: "Revoke",
    }))) return;
    try {
      await api.mcpAdminRevokeSession(sess.id);
    } catch (e) {
      await dialogs.alert({ title: "Could not revoke the session", message: errorMessage(e) });
    }
    load();
  };

  if (!tokens || !clients || !sessions) return (<>{!embedded && <PageHeader title="MCP Admin" />}<div className={embedded ? "flex items-center gap-2 text-muted" : "p-6 flex items-center gap-2 text-muted"}><Spinner /> Loading…</div></>);

  return (
    <>
      {!embedded && <PageHeader title="MCP Admin" />}
      <div className={embedded ? "space-y-4" : "p-6 space-y-4"}>
        <Tabs
          active={tab}
          onChange={setTab}
          tabs={[
            { key: "tokens", label: "API tokens", icon: <KeyRound className="h-4 w-4" />, count: tokens.length },
            { key: "clients", label: "OAuth clients", icon: <Plug className="h-4 w-4" />, count: clients.length },
            { key: "sessions", label: "Sessions", icon: <Fingerprint className="h-4 w-4" />, count: sessions.length },
          ]}
        />
        <section className={clsx("space-y-3", tab !== "tokens" && "hidden")}>
          <p className="text-xs text-muted">Every active API token across all users.</p>
          {tokens.length === 0 ? (
            <EmptyState title="No active tokens" hint="Tokens users create on the MCP Access page appear here." />
          ) : (
            <div className="grid grid-cols-1 md:grid-cols-2 gap-4">
              {tokens.map((t) => (
                <div key={t.id} className="card p-4">
                  <div className="flex items-start justify-between">
                    <div className="min-w-0">
                      <div className="flex items-center gap-2 font-medium">
                        <KeyRound className="h-4 w-4 text-accent" /> {t.name || `token #${t.id}`}
                        {t.readOnly && <span className="text-[10px] uppercase tracking-wide bg-panel2 text-muted rounded px-1.5 py-0.5">read-only</span>}
                      </div>
                      <div className="text-xs text-muted mt-1 flex items-center gap-1">
                        <User className="h-3 w-3" /> {t.username}
                      </div>
                      <div className="text-xs text-muted mt-0.5">
                        {t.sections && t.sections.length > 0 ? <>scope: {t.sections.join(", ")}</> : <>scope: all the owner's sections</>}
                      </div>
                      <div className="text-xs text-muted mt-0.5 flex flex-wrap gap-x-3">
                        <span>created {fmtDate(t.createdAt)}</span>
                        {t.lastUsedAt && <span>· last used {fmtDate(t.lastUsedAt)}</span>}
                        {t.expiresAt && <span className="flex items-center gap-1"><Clock className="h-3 w-3" /> expires {fmtDate(t.expiresAt)}</span>}
                      </div>
                    </div>
                    <button className="btn-ghost px-2 py-1 text-danger" title="Revoke" onClick={() => revokeToken(t)}><Trash2 className="h-4 w-4" /></button>
                  </div>
                </div>
              ))}
            </div>
          )}
        </section>

        <section className={clsx("space-y-3", tab !== "clients" && "hidden")}>
          <p className="text-xs text-muted">Connectors registered through the OAuth flow.</p>
          {clients.length === 0 ? (
            <EmptyState title="No OAuth clients" hint="Clients self-register when a Claude Desktop / Cursor connector first authorizes against this server." />
          ) : (
            <div className="grid grid-cols-1 md:grid-cols-2 gap-4">
              {clients.map((c) => (
                <div key={c.id} className="card p-4">
                  <div className="flex items-start justify-between">
                    <div className="min-w-0">
                      <div className="flex items-center gap-2 font-medium"><Plug className="h-4 w-4 text-accent" /> {c.name || "Unnamed client"}</div>
                      <div className="text-xs text-muted mt-1 font-mono break-all">{c.id}</div>
                      {c.redirectUris && c.redirectUris.length > 0 && (
                        <div className="text-xs text-muted mt-0.5 break-all">redirect: {c.redirectUris.join(", ")}</div>
                      )}
                      <div className="text-xs text-muted mt-0.5">registered {fmtDate(c.createdAt)}</div>
                    </div>
                    <button className="btn-ghost px-2 py-1 text-danger" title="Remove" onClick={() => deleteClient(c)}><Trash2 className="h-4 w-4" /></button>
                  </div>
                </div>
              ))}
            </div>
          )}
        </section>

        <section className={clsx("space-y-3", tab !== "sessions" && "hidden")}>
          <p className="text-xs text-muted">Every live OAuth connector session across all users — one row per authorized pairing, not per short-lived access token.</p>
          {sessions.length === 0 ? (
            <EmptyState title="No active sessions" hint="A session appears once a connector completes the OAuth authorization flow against this server." />
          ) : (
            <div className="grid grid-cols-1 md:grid-cols-2 gap-4">
              {sessions.map((sess) => (
                <div key={sess.id} className="card p-4">
                  <div className="flex items-start justify-between">
                    <div className="min-w-0">
                      <div className="flex items-center gap-2 font-medium">
                        <Fingerprint className="h-4 w-4 text-accent" /> {sess.clientName}
                      </div>
                      <div className="text-xs text-muted mt-1 flex items-center gap-1">
                        <User className="h-3 w-3" /> {sess.username}
                      </div>
                      {(sess.ip || sess.userAgent) && (
                        <div className="text-xs text-muted mt-0.5 break-all">{sess.ip}{sess.ip && sess.userAgent ? " · " : ""}{sess.userAgent}</div>
                      )}
                      <div className="text-xs text-muted mt-0.5 flex flex-wrap gap-x-3">
                        <span>created {fmtDate(sess.createdAt)}</span>
                        <span>· last used {fmtDate(sess.lastUsedAt)}</span>
                        <span className="flex items-center gap-1"><Clock className="h-3 w-3" /> expires {fmtDate(sess.expiresAt)}</span>
                      </div>
                    </div>
                    <button className="btn-ghost px-2 py-1 text-danger" title="Revoke" onClick={() => revokeSession(sess)}><Trash2 className="h-4 w-4" /></button>
                  </div>
                </div>
              ))}
            </div>
          )}
        </section>

        <p className="text-xs text-muted flex items-start gap-1.5">
          <ShieldCheck className="h-4 w-4 text-accent shrink-0 mt-0.5" />
          <span>
          Tokens authenticate AI tools as their owner and never exceed that user's live permissions. Revoking a token,
          removing a client, or revoking one session takes effect immediately. Secrets are never shown here — only
          metadata. How long new tokens may live is set in <strong>Settings → Security</strong>; changing it does not
          affect the tokens listed above, so revoke here anything that should not outlive the new rule.
          </span>
        </p>
      </div>
    </>
  );
}

function fmtDate(s: string): string {
  const d = new Date(s);
  return Number.isNaN(d.getTime()) ? s : d.toLocaleDateString();
}

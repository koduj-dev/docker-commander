import { lazy, Suspense, useCallback, useEffect, useMemo, useRef, useState, type FormEvent, type ReactNode } from "react";
import { Link, useSearchParams } from "react-router-dom";
import clsx from "clsx";
import {
  FolderGit2, Plus, Rocket, Square, Trash2, X, FilePlus, FolderPlus, Upload, Loader2,
  ExternalLink, Save, FileText, FileBox, Folder, Terminal, Pencil, ChevronRight, Download, Search, CheckCircle2, AlertCircle, AlertTriangle, Eye, Boxes,
  LayoutTemplate, Puzzle, KeyRound, Anchor, Server, GitCompare, History, RotateCcw, Lock, Globe,
} from "lucide-react";
import { bytes as fmtBytes } from "../lib/format";
import { api, ApiError } from "../lib/api";
import type { Project, ProjectFile, Stack, ComposeModel, ComposeService, ProjectTemplateMeta, ServiceBlockMeta, ComposeFragmentMeta, TemplateRef, TemplateVariable, Host, DeployPreview, ServiceChange, ProjectRevision, ProjectSecret, DomainMapping, BackupJob } from "../lib/types";
import type { ServerCheck } from "../components/CodeEditor";
import { buildTree, TreeItem } from "../components/FileTree";
import { PageHeader } from "../layout/Shell";
import { EmptyState, Spinner, StateBadge } from "../components/ui";
import { useDialogs } from "../components/Dialog";
import { useCanWriteOn } from "../auth/access";
// CodeMirror is ~440 KB — load it only when a project editor is actually opened.
const CodeEditor = lazy(() => import("../components/CodeEditor").then((m) => ({ default: m.CodeEditor })));
import { getPref, setPref } from "../lib/prefs";
import { useDockerEventTick } from "../lib/dockerEvents";
import { composeOutputText } from "../lib/composeOutput";
import { deployProjectWithPolicyGate, restoreRevisionWithPolicyGate } from "../lib/deployPolicy";
import { resolveServiceState } from "../lib/composeState";
import { gated, useInstanceWideBlocked } from "../components/InstanceWide";

type Output = { title: string; text: string; ok: boolean };
type Kind = "deploy" | "down" | "restart";

// confirmDown asks before `docker compose down` (#392): it removes every
// container and network of the project, and its button sits right next to
// Deploy. Every other remove in the app asks first; so does this.
async function confirmDown(dialogs: ReturnType<typeof useDialogs>, name: string): Promise<boolean> {
  return dialogs.confirm({
    title: `Take "${name}" down?`,
    message: <>This runs <code className="font-mono text-text">docker compose down</code>: every container and network of the project is stopped and removed. Named volumes and the project's files are kept, and Deploy brings it back.</>,
    danger: true,
    confirmLabel: "Down",
  });
}

/**
 * Asks whether to also delete the volumes seeded on a remote host for this
 * project's bind mounts, returning the answer. They hold data and outlive the
 * project like any named volume, so this never assumes — and it stays quiet when
 * there are none (a local project, or an unreachable host reporting nothing).
 *
 * Shared by both delete paths (the project list and the editor's
 * "that was the last file" prompt) so neither can silently skip the offer.
 */
// hostPathsRefusal turns the server's 403 for host paths into what to do about
// it, or returns null for any other error. The project settings can't tell the
// whole answer up front (access may still be loading, or have changed), so the
// refusal itself is explained as well.
export function hostPathsRefusal(e: unknown, mode: "keep" | "enable", hostName: string): string | null {
  if (!(e instanceof ApiError) || e.status !== 403 || !/host paths/i.test(e.message)) return null;
  return mode === "keep"
    ? `This project allows host paths, and keeping that on ${hostName} needs write access to the Hosts section there. Untick "Allow host paths" to move it, or ask an admin.`
    : `Allowing host paths on ${hostName} needs write access to the Hosts section there. Ask an admin, or leave it off.`;
}

async function confirmSeedVolumeCleanup(dialogs: ReturnType<typeof useDialogs>, p: Project): Promise<boolean> {
  if (p.hostId === 0) return false;
  const seeded = await api.projectSeedVolumes(p.id).catch(() => ({ volumes: [] as string[] }));
  if (seeded.volumes.length === 0) return false;
  return dialogs.confirm({
    title: `Also delete ${seeded.volumes.length} seeded volume(s)?`,
    message: `On ${p.hostName || "the target host"} this project has ${seeded.volumes.length} volume(s) holding copies of its bind-mounted files: ${seeded.volumes.join(", ")}. Deleting them discards anything written there since the last deploy. Keep them if you might redeploy this project.`,
    danger: true,
    confirmLabel: "Delete volumes too",
  });
}

function projectState(stack: Stack | undefined): { cls: string; label: string; deployed: boolean } {
  if (!stack) return { cls: "bg-muted/40", label: "Not deployed", deployed: false };
  const total = stack.containers.length;
  if (stack.running === 0) return { cls: "bg-danger text-danger", label: "Stopped", deployed: true };
  if (stack.running === total) return { cls: "bg-ok text-ok", label: "Running", deployed: true };
  return { cls: "bg-warn text-warn", label: "Partial", deployed: true };
}

// isComposeFile reports whether a project file is a compose entry file that
// `docker compose` discovers by default (root-level compose.yaml/.yml,
// docker-compose.yaml/.yml and their .override variants), plus the project's
// configured compose file. Validation is scoped to these.
function isComposeFile(name: string, configured: string): boolean {
  if (!name) return false;
  if (name === configured) return true;
  if (name.includes("/")) return false; // compose files live at the project root
  return /^(docker-)?compose(\.override)?\.ya?ml$/.test(name.toLowerCase());
}

// portConflicts finds host ports published by more than one service in the
// resolved compose model.
function portConflicts(model: ComposeModel): string[] {
  const byKey = new Map<string, string[]>();
  for (const [name, svc] of Object.entries(model.services ?? {})) {
    for (const p of svc.ports ?? []) {
      if (!p.published) continue;
      const key = `${p.published}/${p.protocol ?? "tcp"}`;
      byKey.set(key, [...(byKey.get(key) ?? []), name]);
    }
  }
  const out: string[] = [];
  for (const [key, svcs] of byKey) {
    if (svcs.length > 1) out.push(`Host port ${key} is published by ${svcs.join(", ")}`);
  }
  return out;
}

function buildLabel(b: ComposeService["build"]): string {
  if (!b) return "";
  if (typeof b === "string") return `build: ${b}`;
  return b.context ? `build: ${b.context}` : "build";
}

// serviceStateBadge resolves what a compose service's state badge should say
// (see lib/composeState.ts for the decision logic) by matching it against the
// stack's live containers, by service name.
function serviceStateBadge(name: string, svc: ComposeService, stack: Stack | undefined, lastDeployedProfiles: string[]): ReactNode {
  const containers = stack?.containers.filter((c) => c.service === name) ?? [];
  const r = resolveServiceState(svc, containers, !!stack, lastDeployedProfiles);
  return <StateBadge state={r.state} label={r.label} />;
}

// ComposeSummaryModal renders an overview of the resolved compose model:
// services with their image/ports/volumes, top-level resources, any
// duplicate-host-port conflicts, and (when a live stack is known) each
// service's actual state — correctly telling "excluded by the deployed
// profiles" apart from "stopped". Exported for tests.
export function ComposeSummaryModal({ model, stack, lastDeployedProfiles, onClose }: {
  model: ComposeModel; stack?: Stack; lastDeployedProfiles?: string[]; onClose: () => void;
}) {
  const conflicts = portConflicts(model);
  const services = Object.entries(model.services ?? {});
  const deployedProfiles = lastDeployedProfiles ?? [];
  const tops: [string, string[]][] = [
    ["Networks", Object.keys(model.networks ?? {})],
    ["Volumes", Object.keys(model.volumes ?? {})],
    ["Configs", Object.keys(model.configs ?? {})],
    ["Secrets", Object.keys(model.secrets ?? {})],
  ];
  return (
    <div className="fixed inset-0 z-[60] bg-black/60 grid place-items-center p-6" onClick={(e) => { e.stopPropagation(); onClose(); }}>
      <div className="card w-[70vw] max-w-3xl max-h-[85vh] flex flex-col" onClick={(e) => e.stopPropagation()}>
        <div className="flex items-center gap-2 p-4 border-b border-border">
          <Boxes className="h-4 w-4 text-accent" />
          <span className="font-medium">Compose summary</span>
          {model.name && <span className="text-xs text-muted font-mono">{model.name}</span>}
          <button className="btn-ghost px-2 py-1.5 ml-auto" onClick={onClose}><X className="h-4 w-4" /></button>
        </div>
        <div className="p-4 overflow-auto space-y-3">
          {conflicts.length > 0 && (
            <div className="text-xs text-warn bg-warn/10 border border-warn/30 rounded-md p-2.5 space-y-1">
              {conflicts.map((c, i) => <div key={i}>⚠ {c}</div>)}
            </div>
          )}
          {services.length === 0 ? (
            <div className="text-sm text-muted">No services defined.</div>
          ) : services.map(([name, svc]) => (
            <div key={name} className="border border-border rounded-md p-3">
              <div className="flex items-center gap-2 flex-wrap">
                <span className="font-medium text-sm">{name}</span>
                <span className="text-xs text-muted font-mono break-all">{svc.image ?? buildLabel(svc.build)}</span>
                {svc.restart && <span className="text-[10px] bg-panel2 rounded px-1.5 py-0.5 text-muted">{svc.restart}</span>}
                {!!svc.profiles?.length && (
                  <span className="text-[10px] font-mono text-muted border border-border rounded px-1.5 py-0.5" title="Profiles this service requires">
                    {svc.profiles.join(", ")}
                  </span>
                )}
                <span className="ml-auto">{serviceStateBadge(name, svc, stack, deployedProfiles)}</span>
              </div>
              {!!svc.ports?.length && (
                <div className="mt-1.5 flex flex-wrap gap-1">
                  {svc.ports.map((p, i) => <span key={i} className="text-[10px] font-mono bg-accent/10 text-accent rounded px-1.5 py-0.5">{p.published ?? "?"}→{p.target}/{p.protocol ?? "tcp"}</span>)}
                </div>
              )}
              {!!svc.volumes?.length && (
                <div className="mt-1.5 space-y-0.5 text-[11px] text-muted font-mono">
                  {svc.volumes.map((v, i) => <div key={i} className="break-all">{typeof v === "string" ? v : `${v.source ?? v.type ?? "?"} → ${v.target}`}</div>)}
                </div>
              )}
            </div>
          ))}
          <div className="flex flex-wrap gap-x-6 gap-y-1.5 text-xs pt-1">
            {tops.filter(([, names]) => names.length > 0).map(([label, names]) => (
              <div key={label}><span className="text-muted">{label}:</span> <span className="font-mono">{names.join(", ")}</span></div>
            ))}
          </div>
        </div>
      </div>
    </div>
  );
}

// changeKindMeta labels and colors one ServiceChange's kind. "added"/"removed"
// never recreate a running container (a brand-new one, or an orphan left
// alone); every other kind does, which is why they share the warn treatment —
// the color itself is half of the downtime-risk callout.
function changeKindMeta(kind: ServiceChange["kind"]): { label: string; cls: string } {
  switch (kind) {
    case "added": return { label: "added", cls: "text-ok border-ok/40 bg-ok/10" };
    case "removed": return { label: "orphaned", cls: "text-muted border-border" };
    case "image": return { label: "image", cls: "text-accent border-accent/40 bg-accent/10" };
    case "digest": return { label: "digest drift", cls: "text-accent border-accent/40 bg-accent/10" };
    default: return { label: kind, cls: "text-warn border-warn/40 bg-warn/10" };
  }
}

// truncateMono shortens a long value for compact display; the full value is
// still in the title attr. A "sha256:<64 hex>" digest gets git/Docker-style
// short-hash treatment (sha256: + 12 hex chars) rather than a blind length
// cut — two 64-char hex blobs sitting side by side (from → to) are close to
// unreadable as a diff no matter where they were cut, which is exactly why
// git and Docker both default to a 12-char short hash instead of the full one.
function truncateMono(s: string, max = 64): string {
  const digest = /^sha256:([0-9a-f]{64})$/i.exec(s);
  if (digest) return "sha256:" + digest[1].slice(0, 12);
  return s.length > max ? s.slice(0, max) + "…" : s;
}

// DeployPreviewModal shows what deploying this project would actually change
// — the same comparison the `preview_deploy` MCP tool exposes, as a
// first-class screen rather than an MCP-only capability (see NEXT.md's
// "Deployment plan / diff"). Doubles as the drift-detection view: a change
// can be marked reviewed/accepted ("Ignore") so it stops counting toward
// `active` without disappearing — still visible, still reversible — and
// "Reconcile" is just Deploy from this context (recreating whatever drifted
// to match the file). Exported for tests.
export function DeployPreviewModal({
  preview, projectId, projectName, onClose, onChanged, onReconcile, reconcileBusy,
  title = "Deploy preview", allowIgnore = true,
}: {
  preview: DeployPreview; projectId: number; projectName: string; onClose: () => void;
  onChanged: () => void; onReconcile?: () => void; reconcileBusy?: boolean;
  // A revision-to-revision diff is a historical comparison, not the live
  // drift view — "Ignore" (which persists against the project's CURRENT
  // drift state) and a custom heading don't apply there.
  title?: string; allowIgnore?: boolean;
}) {
  const [busyKey, setBusyKey] = useState<string | null>(null);
  const changes = preview.changes ?? [];
  const active = typeof preview.active === "number" ? preview.active : changes.filter((c) => !c.ignored).length;
  const ignoredCount = changes.length - active;

  const toggleIgnore = async (c: ServiceChange) => {
    const key = `${c.service}:${c.kind}`;
    setBusyKey(key);
    try {
      if (c.ignored) await api.unignoreDrift(projectId, c.service, c.kind);
      else await api.ignoreDrift(projectId, c.service, c.kind, c.from, c.to, c.detail);
      onChanged();
    } finally {
      setBusyKey(null);
    }
  };

  return (
    <div className="fixed inset-0 z-[60] bg-black/60 grid place-items-center p-6" onClick={(e) => { e.stopPropagation(); onClose(); }}>
      <div className="card w-[70vw] max-w-3xl max-h-[85vh] flex flex-col" onClick={(e) => e.stopPropagation()}>
        <div className="flex items-center gap-2 p-4 border-b border-border">
          <GitCompare className="h-4 w-4 text-accent" />
          <span className="font-medium">{title}</span>
          <span className="text-xs text-muted font-mono">{projectName}</span>
          <button className="btn-ghost px-2 py-1.5 ml-auto" onClick={onClose}><X className="h-4 w-4" /></button>
        </div>
        <div className="p-4 overflow-auto space-y-3">
          {!preview.valid ? (
            <div className="text-sm text-danger flex items-start gap-2">
              <AlertCircle className="h-4 w-4 shrink-0 mt-0.5" /> {preview.error || "could not compute a preview"}
            </div>
          ) : changes.length === 0 ? (
            <div className="text-sm text-muted flex items-center gap-2">
              <CheckCircle2 className="h-4 w-4 text-ok" /> Nothing would change — {preview.unchanged ?? 0} service(s) already match.
            </div>
          ) : (
            <>
              <div className="text-xs text-muted">
                {active} active change{active === 1 ? "" : "s"}
                {allowIgnore && ignoredCount > 0 && <> — {ignoredCount} ignored</>}
                {typeof preview.unchanged === "number" && preview.unchanged > 0 && <> — {preview.unchanged} unchanged</>}
              </div>
              {changes.map((c, i) => {
                const meta = changeKindMeta(c.kind);
                const key = `${c.service}:${c.kind}`;
                return (
                  <div key={i} className={clsx("border border-border rounded-md p-2.5 text-sm", c.ignored && "opacity-60")}>
                    <div className="flex items-center gap-2 flex-wrap">
                      <span className="font-medium">{c.service}</span>
                      <span className={clsx("text-[10px] uppercase tracking-wide border rounded px-1.5 py-0.5", meta.cls)}>{meta.label}</span>
                      {c.recreates && (
                        <span className="text-[10px] text-warn border border-warn/40 bg-warn/10 rounded px-1.5 py-0.5 flex items-center gap-1" title="Applying this recreates the running container">
                          <AlertTriangle className="h-3 w-3" /> recreates
                        </span>
                      )}
                      {allowIgnore && c.ignored && (
                        <span className="text-[10px] text-muted border border-border rounded px-1.5 py-0.5" title="Reviewed and accepted — no longer counted as active drift">ignored</span>
                      )}
                      {allowIgnore && (
                        <button
                          className="btn-ghost px-2 py-0.5 text-[11px] ml-auto disabled:opacity-40"
                          disabled={busyKey === key}
                          onClick={() => toggleIgnore(c)}
                          title={c.ignored ? "Count this drift again" : "Mark this drift reviewed and accepted"}
                        >
                          {busyKey === key ? <Loader2 className="h-3 w-3 animate-spin" /> : c.ignored ? "Unignore" : "Ignore"}
                        </button>
                      )}
                    </div>
                    {(c.from || c.to) && (
                      <div className="mt-1 text-xs font-mono text-muted break-all">
                        {c.from && <span className="line-through opacity-70" title={c.from}>{truncateMono(c.from)}</span>}
                        {c.from && c.to && <span className="mx-1">→</span>}
                        {c.to && <span className="text-text" title={c.to}>{truncateMono(c.to)}</span>}
                      </div>
                    )}
                    {c.detail && <div className="mt-1 text-xs text-muted">{c.detail}</div>}
                  </div>
                );
              })}
            </>
          )}
        </div>
        {preview.valid && active > 0 && onReconcile && (
          <div className="flex justify-end gap-2 p-3 border-t border-border">
            <button className="btn-primary px-3 py-1.5 text-sm disabled:opacity-40" disabled={reconcileBusy} onClick={onReconcile} title="Deploy now to apply these changes">
              {reconcileBusy ? <Loader2 className="h-4 w-4 animate-spin" /> : <Rocket className="h-4 w-4" />} Reconcile now
            </button>
          </div>
        )}
      </div>
    </div>
  );
}

// RevisionHistoryModal lists a project's deploy history (see NEXT.md's
// "Deployment revisions and rollback") — each entry immutable, with a diff
// against what's currently running (reusing DeployPreviewModal, read-only:
// a revision comparison isn't the live drift-ignore state) and a Restore
// action that overwrites the project's files with that revision and
// redeploys it, pinning any image with a recorded digest so a mutable tag
// can't quietly change what comes back.
export function RevisionHistoryModal({ project, onClose, onOutput, onRestored }: {
  project: Project; onClose: () => void; onOutput: (o: Output) => void;
  // Restore overwrites the project's files on disk (and redeploys with the
  // restored revision's own profiles) out from under the editor sitting
  // open behind this modal — without telling it to reload, the editor kept
  // showing the pre-restore buffer and profile badges until closed and
  // reopened, which reads as "restore didn't actually do anything" even
  // though the live files and the running container were already correct.
  onRestored?: (profiles: string[]) => void;
}) {
  const [revisions, setRevisions] = useState<ProjectRevision[] | null>(null);
  const [diffFor, setDiffFor] = useState<ProjectRevision | null>(null);
  const [diffPreview, setDiffPreview] = useState<DeployPreview | null>(null);
  const [busy, setBusy] = useState("");
  const dialogs = useDialogs();

  const load = useCallback(() => {
    api.listRevisions(project.id).then(setRevisions).catch(() => setRevisions([]));
  }, [project.id]);
  useEffect(() => { load(); }, [load]);

  const openDiff = async (rev: ProjectRevision) => {
    setBusy(`diff-${rev.revision}`);
    try {
      const d = await api.diffRevision(project.id, rev.revision, "current");
      setDiffFor(rev);
      setDiffPreview(d);
    } catch (e) {
      onOutput({ title: `Revision ${rev.revision} — diff`, text: e instanceof Error ? e.message : "failed", ok: false });
    } finally {
      setBusy("");
    }
  };

  const restore = async (rev: ProjectRevision) => {
    if (!(await dialogs.confirm({
      title: `Restore revision ${rev.revision}?`,
      message: "This overwrites the project's current files with that revision's and redeploys it. Any unsaved edits in the editor will be lost.",
      danger: true, confirmLabel: "Restore",
    }))) return;
    setBusy(`restore-${rev.revision}`);
    try {
      const r = await restoreRevisionWithPolicyGate(project.id, rev.revision, dialogs);
      onOutput({ title: `${project.name} — restore to revision ${rev.revision}`, text: composeOutputText(r), ok: r.ok });
      if (r.ok) { load(); onRestored?.(rev.profiles); onClose(); }
    } catch (e) {
      onOutput({ title: `${project.name} — restore`, text: e instanceof Error ? e.message : "failed", ok: false });
    } finally {
      setBusy("");
    }
  };

  return (
    <div className="fixed inset-0 z-[55] bg-black/60 grid place-items-center p-6" onClick={(e) => { e.stopPropagation(); onClose(); }}>
      <div className="card w-[70vw] max-w-3xl max-h-[85vh] flex flex-col" onClick={(e) => e.stopPropagation()}>
        <div className="flex items-center gap-2 p-4 border-b border-border">
          <History className="h-4 w-4 text-accent" />
          <span className="font-medium">Deploy history</span>
          <span className="text-xs text-muted font-mono">{project.name}</span>
          <button className="btn-ghost px-2 py-1.5 ml-auto" onClick={onClose}><X className="h-4 w-4" /></button>
        </div>
        <div className="p-4 overflow-auto space-y-2">
          {revisions === null ? (
            <div className="flex items-center gap-2 text-sm text-muted"><Spinner /> Loading…</div>
          ) : revisions.length === 0 ? (
            <div className="text-sm text-muted">No deploys recorded yet — the history starts with the next one.</div>
          ) : revisions.map((rev) => (
            <div key={rev.id} className="border border-border rounded-md p-3 text-sm">
              <div className="flex items-center gap-2 flex-wrap">
                <span className="font-medium">Revision {rev.revision}</span>
                {!rev.valid && (
                  <span className="text-[10px] uppercase tracking-wide border border-danger/40 text-danger rounded px-1.5 py-0.5">invalid</span>
                )}
                <span className="text-xs text-muted ml-auto">{new Date(rev.createdAt).toLocaleString()}</span>
              </div>
              <div className="mt-1 text-xs text-muted">
                {rev.author && <>by <span className="font-mono">{rev.author}</span> — </>}
                {rev.profiles.length > 0 ? `profiles: ${rev.profiles.join(", ")}` : "no profiles"}
              </div>
              {rev.reason && <div className="mt-1 text-xs text-text/90">{rev.reason}</div>}
              {rev.images.length > 0 && (
                <div className="mt-1.5 flex flex-wrap gap-1">
                  {rev.images.map((img) => (
                    <span key={img.service} className="text-[10px] font-mono bg-panel2 rounded px-1.5 py-0.5 text-muted" title={img.digest ? `${img.image}@${img.digest}` : img.image}>
                      {img.service}: {img.image}
                    </span>
                  ))}
                </div>
              )}
              <div className="mt-2 flex justify-end gap-2">
                <button className="btn-ghost px-2 py-1 text-xs disabled:opacity-40" disabled={busy === `diff-${rev.revision}`} onClick={() => openDiff(rev)}>
                  {busy === `diff-${rev.revision}` ? <Loader2 className="h-3.5 w-3.5 animate-spin" /> : <GitCompare className="h-3.5 w-3.5" />} Diff vs current
                </button>
                <button className="btn-ghost px-2 py-1 text-xs text-warn disabled:opacity-40" disabled={busy === `restore-${rev.revision}`} onClick={() => restore(rev)}>
                  {busy === `restore-${rev.revision}` ? <Loader2 className="h-3.5 w-3.5 animate-spin" /> : <RotateCcw className="h-3.5 w-3.5" />} Restore
                </button>
              </div>
            </div>
          ))}
        </div>
      </div>
      {diffPreview && diffFor && (
        <DeployPreviewModal
          preview={diffPreview}
          projectId={project.id}
          projectName={project.name}
          title={`Revision ${diffFor.revision} vs current`}
          allowIgnore={false}
          onClose={() => { setDiffPreview(null); setDiffFor(null); }}
          onChanged={() => {}}
        />
      )}
    </div>
  );
}

// ProjectSecretsModal manages a project's named secrets (see NEXT.md's
// "Project secrets"): reference one from the compose file via plain ${NAME}
// interpolation. The value is write-only — the list never carries it, and
// updating a secret asks for a fresh value rather than showing the old one.
export function ProjectSecretsModal({ project, onClose }: { project: Project; onClose: () => void }) {
  const [secrets, setSecrets] = useState<ProjectSecret[] | null>(null);
  const [newName, setNewName] = useState("");
  const [newValue, setNewValue] = useState("");
  const [editing, setEditing] = useState<string | null>(null);
  const [editValue, setEditValue] = useState("");
  const [busy, setBusy] = useState("");
  const [err, setErr] = useState("");
  const dialogs = useDialogs();

  const load = useCallback(() => {
    api.listProjectSecrets(project.id).then(setSecrets).catch(() => setSecrets([]));
  }, [project.id]);
  useEffect(() => { load(); }, [load]);

  const create = async (e: FormEvent) => {
    e.preventDefault();
    if (!newName.trim() || !newValue) return;
    setBusy("create");
    setErr("");
    try {
      await api.createProjectSecret(project.id, newName.trim(), newValue);
      setNewName("");
      setNewValue("");
      load();
    } catch (e) {
      setErr(e instanceof Error ? e.message : "failed to create secret");
    } finally {
      setBusy("");
    }
  };

  const saveEdit = async (name: string) => {
    if (!editValue) return;
    setBusy(`update-${name}`);
    setErr("");
    try {
      await api.updateProjectSecret(project.id, name, editValue);
      setEditing(null);
      setEditValue("");
      load();
    } catch (e) {
      setErr(e instanceof Error ? e.message : "failed to update secret");
    } finally {
      setBusy("");
    }
  };

  const remove = async (name: string) => {
    if (!(await dialogs.confirm({
      title: `Delete secret "${name}"?`,
      message: "Any compose service still referencing ${" + name + "} will fail to resolve on the next deploy.",
      danger: true, confirmLabel: "Delete",
    }))) return;
    setBusy(`delete-${name}`);
    try {
      await api.deleteProjectSecret(project.id, name);
      load();
    } catch (e) {
      setErr(e instanceof Error ? e.message : "failed to delete secret");
    } finally {
      setBusy("");
    }
  };

  return (
    <div className="fixed inset-0 z-[55] bg-black/60 grid place-items-center p-6" onClick={(e) => { e.stopPropagation(); onClose(); }}>
      <div className="card w-full max-w-2xl flex flex-col max-h-[88vh]" onClick={(e) => e.stopPropagation()}>
        <div className="flex items-center gap-2 p-4 border-b border-border">
          <Lock className="h-4 w-4 text-accent" />
          <span className="font-medium">Secrets</span>
          <span className="text-xs text-muted font-mono">{project.name}</span>
          <button className="btn-ghost px-2 py-1.5 ml-auto" onClick={onClose}><X className="h-4 w-4" /></button>
        </div>
        <div className="p-4 space-y-3 overflow-y-auto">
          <p className="text-xs text-muted">
            Reference a secret from the compose file with <code className="font-mono">${"{NAME}"}</code>, exactly
            like any other environment variable. The value is encrypted at rest and never shown again after it's
            saved — previews, diffs and revision history show a stable placeholder instead.
          </p>
          {err && (
            <div className="text-sm text-danger flex items-center gap-2"><AlertCircle className="h-4 w-4 shrink-0" /> {err}</div>
          )}
          {secrets === null ? (
            <div className="flex items-center gap-2 text-sm text-muted"><Spinner /> Loading…</div>
          ) : secrets.length === 0 ? (
            <div className="text-sm text-muted">No secrets yet.</div>
          ) : (
            <div className="space-y-2">
              {secrets.map((sec) => (
                <div key={sec.id} className="card p-3 flex items-start gap-3">
                  <div className="min-w-0 flex-1">
                    <div className="font-mono text-sm">{sec.name}</div>
                    <div className="text-xs text-muted">updated {new Date(sec.updatedAt).toLocaleString()}</div>
                    {editing === sec.name && (
                      <form className="mt-2 flex gap-2" onSubmit={(e) => { e.preventDefault(); saveEdit(sec.name); }}>
                        <input
                          type="password" autoFocus className="input flex-1 text-sm" placeholder="new value"
                          value={editValue} onChange={(e) => setEditValue(e.target.value)}
                        />
                        <button type="submit" className="btn-primary px-2 py-1 text-xs disabled:opacity-40" disabled={!editValue || busy === `update-${sec.name}`}>
                          {busy === `update-${sec.name}` ? <Loader2 className="h-3.5 w-3.5 animate-spin" /> : <Save className="h-3.5 w-3.5" />}
                        </button>
                        <button type="button" className="btn-ghost px-2 py-1 text-xs" onClick={() => { setEditing(null); setEditValue(""); }}>Cancel</button>
                      </form>
                    )}
                  </div>
                  <div className="shrink-0 flex items-center gap-1">
                    <button className="btn-ghost px-2 py-1" title="Update value" onClick={() => { setEditing(sec.name); setEditValue(""); }}>
                      <Pencil className="h-4 w-4" />
                    </button>
                    <button
                      className="btn-ghost px-2 py-1 text-danger disabled:opacity-40" title="Delete"
                      disabled={busy === `delete-${sec.name}`} onClick={() => remove(sec.name)}
                    >
                      {busy === `delete-${sec.name}` ? <Loader2 className="h-4 w-4 animate-spin" /> : <Trash2 className="h-4 w-4" />}
                    </button>
                  </div>
                </div>
              ))}
            </div>
          )}
        </div>
        <form className="flex items-end gap-2 p-4 border-t border-border" onSubmit={create}>
          <div className="flex-1">
            <label className="label">Name</label>
            <input
              className="input w-full text-sm font-mono" placeholder="DB_PASSWORD"
              value={newName} onChange={(e) => setNewName(e.target.value)}
            />
          </div>
          <div className="flex-1">
            <label className="label">Value</label>
            <input
              type="password" className="input w-full text-sm" placeholder="value"
              value={newValue} onChange={(e) => setNewValue(e.target.value)}
            />
          </div>
          <button type="submit" className="btn-primary px-3 py-1.5 text-sm disabled:opacity-40" disabled={!newName.trim() || !newValue || busy === "create"}>
            {busy === "create" ? <Loader2 className="h-4 w-4 animate-spin" /> : <Plus className="h-4 w-4" />} Add
          </button>
        </form>
      </div>
    </div>
  );
}

// ProjectDomainsModal manages a project's domain -> service:port mappings. The
// embedded reverse proxy routes them only when it is enabled (DC_PROXY_ENABLED
// with ACME mode) and only for local-host projects, which the modal says up
// front: a mapping on its own is not proof that anything is served.
export function ProjectDomainsModal({ project, onClose }: { project: Project; onClose: () => void }) {
  const [mappings, setMappings] = useState<DomainMapping[] | null>(null);
  const [services, setServices] = useState<string[]>([]);
  const [newDomain, setNewDomain] = useState("");
  const [newService, setNewService] = useState("");
  const [newPort, setNewPort] = useState("");
  const [busy, setBusy] = useState("");
  const [err, setErr] = useState("");
  const [editingID, setEditingID] = useState<number | null>(null);
  const [editService, setEditService] = useState("");
  const [editPort, setEditPort] = useState("");
  const dialogs = useDialogs();

  const load = useCallback(() => {
    api.listDomainMappings(project.id).then(setMappings).catch(() => setMappings([]));
  }, [project.id]);
  useEffect(() => { load(); }, [load]);
  useEffect(() => {
    api.listDomainMappingServices(project.id).then((res) => {
      const names = res.services ?? [];
      setServices(names);
      setNewService((cur) => cur || names[0] || "");
    }).catch(() => {});
  }, [project.id]);

  const create = async (e: FormEvent) => {
    e.preventDefault();
    const port = Number(newPort);
    if (!newDomain.trim() || !newService || !port) return;
    setBusy("create");
    setErr("");
    try {
      await api.createDomainMapping(project.id, { domain: newDomain.trim(), service: newService, targetPort: port, tlsMode: "acme" });
      setNewDomain("");
      setNewPort("");
      load();
    } catch (e) {
      setErr(e instanceof Error ? e.message : "failed to create domain mapping");
    } finally {
      setBusy("");
    }
  };

  const startEdit = (m: DomainMapping) => {
    setEditingID(m.id);
    setEditService(m.service);
    setEditPort(String(m.targetPort));
    setErr("");
  };

  const saveEdit = async (m: DomainMapping) => {
    const port = Number(editPort);
    if (!editService || !port) return;
    setBusy(`edit-${m.id}`);
    setErr("");
    try {
      await api.updateDomainMapping(project.id, m.id, { domain: m.domain, service: editService, targetPort: port, tlsMode: "acme" });
      setEditingID(null);
      load();
    } catch (e) {
      setErr(e instanceof Error ? e.message : "failed to update domain mapping");
    } finally {
      setBusy("");
    }
  };

  const remove = async (m: DomainMapping) => {
    if (!(await dialogs.confirm({
      title: `Delete domain "${m.domain}"?`,
      message: "If the embedded reverse proxy is serving this domain, it stops being served as soon as the mapping is deleted.",
      danger: true, confirmLabel: "Delete",
    }))) return;
    setBusy(`delete-${m.id}`);
    try {
      await api.deleteDomainMapping(project.id, m.id);
      load();
    } catch (e) {
      setErr(e instanceof Error ? e.message : "failed to delete domain mapping");
    } finally {
      setBusy("");
    }
  };

  return (
    <div className="fixed inset-0 z-[55] bg-black/60 grid place-items-center p-6" onClick={(e) => { e.stopPropagation(); onClose(); }}>
      <div className="card w-full max-w-2xl flex flex-col max-h-[88vh]" onClick={(e) => e.stopPropagation()}>
        <div className="flex items-center gap-2 p-4 border-b border-border">
          <Globe className="h-4 w-4 text-accent" />
          <span className="font-medium">Domains</span>
          <span className="text-xs text-muted font-mono">{project.name}</span>
          <button className="btn-ghost px-2 py-1.5 ml-auto" onClick={onClose}><X className="h-4 w-4" /></button>
        </div>
        <div className="p-4 space-y-3 overflow-y-auto">
          <p className="text-xs text-muted flex items-start gap-2">
            <AlertTriangle className="h-3.5 w-3.5 shrink-0 mt-0.5 text-warn" />
            <span>
              These domains are served only when the server runs the embedded reverse proxy
              (<code>DC_PROXY_ENABLED=1</code> with ACME mode) and only for projects on the local host.
              Otherwise the mapping is just recorded and nothing listens on these domains.
            </span>
          </p>
          {err && (
            <div className="text-sm text-danger flex items-center gap-2"><AlertCircle className="h-4 w-4 shrink-0" /> {err}</div>
          )}
          {mappings === null ? (
            <div className="flex items-center gap-2 text-sm text-muted"><Spinner /> Loading…</div>
          ) : mappings.length === 0 ? (
            <div className="text-sm text-muted">No domains yet.</div>
          ) : (
            <div className="space-y-2">
              {mappings.map((m) => (
                <div key={m.id} className="card p-3 flex items-start gap-3">
                  <div className="min-w-0 flex-1">
                    <div className="font-mono text-sm">{m.domain}</div>
                    {editingID === m.id ? (
                      <form
                        className="mt-2 flex items-end gap-2"
                        onSubmit={(e) => { e.preventDefault(); saveEdit(m); }}
                      >
                        <select className="input text-xs" value={editService} onChange={(e) => setEditService(e.target.value)}>
                          {services.length === 0 && <option value={editService}>{editService}</option>}
                          {services.map((s) => <option key={s} value={s}>{s}</option>)}
                        </select>
                        <input
                          type="number" min={1} max={65535} className="input w-24 text-xs" placeholder="port"
                          value={editPort} onChange={(e) => setEditPort(e.target.value)}
                        />
                        <button type="submit" className="btn-primary px-2 py-1 text-xs disabled:opacity-40" disabled={!editService || !editPort || busy === `edit-${m.id}`}>
                          {busy === `edit-${m.id}` ? <Loader2 className="h-3.5 w-3.5 animate-spin" /> : <Save className="h-3.5 w-3.5" />}
                        </button>
                        <button type="button" className="btn-ghost px-2 py-1 text-xs" onClick={() => setEditingID(null)}>Cancel</button>
                      </form>
                    ) : (
                      <div className="text-xs text-muted">{m.service}:{m.targetPort} · Let&apos;s Encrypt (automatic)</div>
                    )}
                  </div>
                  <div className="shrink-0 flex items-center gap-1">
                    <button className="btn-ghost px-2 py-1" title="Edit" onClick={() => startEdit(m)}>
                      <Pencil className="h-4 w-4" />
                    </button>
                    <button
                      className="btn-ghost px-2 py-1 text-danger disabled:opacity-40" title="Delete"
                      disabled={busy === `delete-${m.id}`} onClick={() => remove(m)}
                    >
                      {busy === `delete-${m.id}` ? <Loader2 className="h-4 w-4 animate-spin" /> : <Trash2 className="h-4 w-4" />}
                    </button>
                  </div>
                </div>
              ))}
            </div>
          )}
        </div>
        <form className="flex items-end gap-2 p-4 border-t border-border" onSubmit={create}>
          <div className="flex-1">
            <label className="label">Domain</label>
            <input
              className="input w-full text-sm font-mono" placeholder="app.example.com"
              value={newDomain} onChange={(e) => setNewDomain(e.target.value)}
            />
          </div>
          <div className="flex-1">
            <label className="label">Service</label>
            <select className="input w-full text-sm" value={newService} onChange={(e) => setNewService(e.target.value)}>
              {services.length === 0 && <option value="">no services found</option>}
              {services.map((s) => <option key={s} value={s}>{s}</option>)}
            </select>
          </div>
          <div className="w-28">
            <label className="label">Port</label>
            <input
              type="number" min={1} max={65535} className="input w-full text-sm" placeholder="8080"
              value={newPort} onChange={(e) => setNewPort(e.target.value)}
            />
          </div>
          <button type="submit" className="btn-primary px-3 py-1.5 text-sm disabled:opacity-40" disabled={!newDomain.trim() || !newService || !newPort || busy === "create"}>
            {busy === "create" ? <Loader2 className="h-4 w-4 animate-spin" /> : <Plus className="h-4 w-4" />} Add
          </button>
        </form>
      </div>
    </div>
  );
}

// isDockerfile reports whether a file is a Dockerfile (Dockerfile, Dockerfile.*,
// *.dockerfile) — these can live in subdirectories, unlike compose files.
function isDockerfile(name: string): boolean {
  if (!name) return false;
  const base = (name.split("/").pop() ?? "").toLowerCase();
  return base === "dockerfile" || base.startsWith("dockerfile.") || base.endsWith(".dockerfile");
}

// downloadText triggers a client-side download of in-memory text.
function downloadText(name: string, content: string) {
  const url = URL.createObjectURL(new Blob([content], { type: "text/plain" }));
  const a = document.createElement("a");
  a.href = url;
  a.download = name.split("/").pop() || name;
  a.click();
  URL.revokeObjectURL(url);
}

export function Projects() {
  const [projects, setProjects] = useState<Project[] | null>(null);
  const [composeAvailable, setComposeAvailable] = useState(true);
  const [stacks, setStacks] = useState<Stack[]>([]);
  const [busy, setBusy] = useState(""); // slug acting
  const [editing, setEditing] = useState<Project | null>(null);
  const [editMeta, setEditMeta] = useState<Project | null>(null);
  const [secretsFor, setSecretsFor] = useState<Project | null>(null);
  const [domainsFor, setDomainsFor] = useState<Project | null>(null);
  const [hosts, setHosts] = useState<Host[]>([]);
  const [output, setOutput] = useState<Output | null>(null);
  const [expanded, setExpanded] = useState<Set<number>>(new Set());
  const [query, setQuery] = useState(() => getPref<string>("projects.query", ""));
  const [showNew, setShowNew] = useState(false);
  const [searchParams, setSearchParams] = useSearchParams();
  const dialogs = useDialogs();
  const tick = useDockerEventTick();
  // Indexed by project id, for the small backup-status badge in each project's
  // header row. Fetching fails silently (403) for a non-admin — backup jobs
  // are admin-only — so the badge just doesn't render for them.
  const [backupJobs, setBackupJobs] = useState<Map<number, BackupJob>>(new Map());

  const load = useCallback(() => {
    api.projects().then((r) => { setProjects(r.projects); setComposeAvailable(r.composeAvailable); }).catch(() => setProjects([]));
    api.stacks().then(setStacks).catch(() => {});
    api.hosts().then(setHosts).catch(() => {}); // best-effort: needs the "hosts" section
    api.backupJobs()
      .then((jobs) => {
        const byProject = new Map<number, BackupJob>();
        for (const j of jobs) if (j.scope === "project") byProject.set(j.projectId, j);
        setBackupJobs(byProject);
      })
      .catch(() => {});
  }, []);
  useEffect(() => load(), [load, tick]);

  const stackBySlug = useMemo(() => {
    const m = new Map<string, Stack>();
    for (const s of stacks) m.set(s.project, s);
    return m;
  }, [stacks]);

  // ?open=<slug> (from "Open in Projects") opens that project's editor.
  useEffect(() => {
    const open = searchParams.get("open");
    if (open && projects) {
      const p = projects.find((x) => x.slug === open);
      if (p) setEditing(p);
      setSearchParams({}, { replace: true });
    }
  }, [projects, searchParams, setSearchParams]);

  const toggleExpand = (id: number) => setExpanded((s) => { const n = new Set(s); n.has(id) ? n.delete(id) : n.add(id); return n; });

  const setSearch = (q: string) => { setQuery(q); setPref("projects.query", q); };
  const onCreated = (p: Project) => { setShowNew(false); load(); setEditing(p); };


  const runCompose = async (p: Project, kind: Kind) => {
    if (kind === "down" && !(await confirmDown(dialogs, p.name))) return;
    setBusy(p.slug);
    try {
      const r = kind === "deploy" ? await deployProjectWithPolicyGate(p.id, getPref<string[]>(`projects.profiles.${p.slug}`, []), dialogs)
        : kind === "down" ? await api.downProject(p.id) : await api.restartProject(p.id);
      setOutput({ title: `${p.name} — ${kind}`, text: composeOutputText(r), ok: r.ok });
      load();
    } catch (e) {
      setOutput({ title: `${p.name} — ${kind}`, text: e instanceof Error ? e.message : "failed", ok: false });
    } finally {
      setBusy("");
    }
  };

  const remove = async (p: Project) => {
    if (!(await dialogs.confirm({ title: `Delete project "${p.name}"?`, message: "This removes its folder and all files.", danger: true, confirmLabel: "Delete" }))) return;
    const alsoVolumes = await confirmSeedVolumeCleanup(dialogs, p);
    setBusy(p.slug);
    const report = (r: { removedVolumes?: string[]; volumeError?: string }) => {
      if (r.volumeError) {
        dialogs.alert({ title: "Project deleted, volumes not", message: r.volumeError });
      }
    };
    try {
      report(await api.deleteProject(p.id, false, alsoVolumes));
      load();
    } catch (e) {
      if (e instanceof ApiError && e.status === 409) {
        if (await dialogs.confirm({ title: `"${p.name}" is deployed`, message: "Run docker compose down and delete it anyway?", danger: true, confirmLabel: "Down & delete" })) {
          try { report(await api.deleteProject(p.id, true, alsoVolumes)); load(); }
          catch (e2) { dialogs.alert({ title: "Delete failed", message: e2 instanceof Error ? e2.message : "unknown error" }); }
        }
      } else {
        dialogs.alert({ title: "Delete failed", message: e instanceof Error ? e.message : "unknown error" });
      }
    } finally {
      setBusy("");
    }
  };

  if (!projects)
    return (<><PageHeader title="Projects" /><div className="p-6 flex items-center gap-2 text-muted"><Spinner /> Loading…</div></>);

  const editStack = editing ? stackBySlug.get(editing.slug) : undefined;
  const q = query.trim().toLowerCase();
  const shown = q ? projects.filter((p) => p.name.toLowerCase().includes(q) || p.slug.toLowerCase().includes(q)) : projects;

  return (
    <>
      <PageHeader title="Projects" actions={<button className="btn-primary px-3 py-1.5 text-sm" onClick={() => setShowNew(true)}><Plus className="h-4 w-4" /> New project</button>} />
      <div className="p-6 space-y-3">
        {!composeAvailable && (
          <div className="card p-3 text-sm text-warn flex items-center gap-2">
            <Terminal className="h-4 w-4 shrink-0" />
            The <code>docker compose</code> CLI isn't available on the host running Docker Commander — you can edit files, but Deploy/Down are disabled.
          </div>
        )}
        <p className="text-xs text-muted">Projects are managed compose folders deployed with <strong>docker&nbsp;compose</strong> — on the local Docker host, or on a remote host you pick in the project's settings. Deploying to a remote host copies any bind-mounted paths into volumes there. A deployed project also appears on the Stacks page.</p>

        {projects.length === 0 ? (
          <EmptyState title="No projects yet" hint="Create a project to edit a compose file plus its sidecar configs and scripts, then deploy it." />
        ) : (
          <>
            <div className="flex items-center gap-3">
              <div className="relative flex-1">
                <Search className="absolute left-2.5 top-2.5 h-4 w-4 text-muted" />
                <input className="input pl-8 py-1.5" placeholder="Filter projects…" value={query} onChange={(e) => setSearch(e.target.value)} />
              </div>
              <span className="text-xs text-muted shrink-0">{shown.length} of {projects.length}</span>
            </div>
            {shown.length === 0 ? (
              <p className="text-sm text-muted">No projects match “{query}”.</p>
            ) : (
              shown.map((p) => {
            const stack = stackBySlug.get(p.slug);
            const st = projectState(stack);
            const acting = busy === p.slug;
            const isOpen = expanded.has(p.id);
            return (
              <div key={p.id} className="card p-4">
                <div className="flex items-center gap-3">
                  <button className="shrink-0 text-muted" onClick={() => toggleExpand(p.id)} title={isOpen ? "Collapse" : "Expand"}>
                    <ChevronRight className={`h-4 w-4 transition-transform ${isOpen ? "rotate-90" : ""}`} />
                  </button>
                  <span className={`h-2.5 w-2.5 rounded-full shrink-0 ${st.cls}`} style={st.deployed ? { boxShadow: "0 0 6px currentColor" } : undefined} title={st.label} />
                  <FolderGit2 className="h-4 w-4 text-accent shrink-0" />
                  <button className="min-w-0 text-left" onClick={() => setEditing(p)}>
                    <div className="font-medium truncate hover:text-accent flex items-center gap-1.5">
                      {p.name}
                      {p.hostName && <span className="text-[10px] font-normal bg-panel2 text-muted rounded px-1.5 py-0.5 inline-flex items-center gap-1"><Server className="h-3 w-3" />{p.hostName}</span>}
                      {backupJobs.has(p.id) && (() => {
                        const bj = backupJobs.get(p.id)!;
                        const cls = bj.lastRunAt ? (bj.lastRunOk ? "bg-ok/15 text-ok" : "bg-danger/15 text-danger") : "bg-panel2 text-muted";
                        return (
                          <span className={`text-[10px] font-normal rounded px-1.5 py-0.5 ${cls}`} title={bj.lastRunDetail || undefined}>
                            backup: {bj.lastRunAt ? (bj.lastRunOk ? "ok" : "failed") : "never run"}
                          </span>
                        );
                      })()}
                    </div>
                    <div className="text-xs text-muted font-mono truncate">{p.slug}{stack ? ` · ${stack.running}/${stack.containers.length} running` : ""}</div>
                  </button>
                  <div className="flex items-center gap-1 shrink-0 ml-auto">
                    {acting ? <Loader2 className="h-4 w-4 animate-spin text-muted" /> : (
                      <>
                        <button className="btn-ghost px-2 py-1" title="Edit files" onClick={() => setEditing(p)}><FileText className="h-4 w-4" /></button>
                        <button className="btn-ghost px-2 py-1" title="Settings (name, host)" onClick={() => setEditMeta(p)}><Pencil className="h-4 w-4" /></button>
                        <button className="btn-ghost px-2 py-1" title="Secrets" onClick={() => setSecretsFor(p)}><Lock className="h-4 w-4" /></button>
                        <button className="btn-ghost px-2 py-1" title="Domains" onClick={() => setDomainsFor(p)}><Globe className="h-4 w-4" /></button>
                        {st.deployed ? (
                          <>
                            <button className="btn-ghost px-2 py-1 text-accent disabled:opacity-40" title="Redeploy (docker compose up -d)" disabled={!composeAvailable} onClick={() => runCompose(p, "deploy")}><Rocket className="h-4 w-4" /></button>
                            <button className="btn-ghost px-2 py-1 disabled:opacity-40" title="Down" disabled={!composeAvailable} onClick={() => runCompose(p, "down")}><Square className="h-4 w-4" /></button>
                            <Link className="btn-ghost px-2 py-1" title="Open in Stacks" to={`/stacks?focus=${encodeURIComponent(p.slug)}`}><ExternalLink className="h-4 w-4" /></Link>
                          </>
                        ) : (
                          <button className="btn-ghost px-2 py-1 text-accent disabled:opacity-40" title={composeAvailable ? "Deploy" : "docker compose CLI not available"} disabled={!composeAvailable} onClick={() => runCompose(p, "deploy")}><Rocket className="h-4 w-4" /></button>
                        )}
                        <button className="btn-ghost px-2 py-1 text-danger" title="Delete project" onClick={() => remove(p)}><Trash2 className="h-4 w-4" /></button>
                      </>
                    )}
                  </div>
                </div>

                {isOpen && (
                  <div className="mt-3 rounded-lg border border-border">
                    {!stack ? (
                      <div className="px-3 py-2 text-sm text-muted">Not deployed.</div>
                    ) : (
                      stack.containers.map((c, i) => (
                        <div key={c.id} className={`flex items-center gap-3 px-3 py-2 text-sm ${i > 0 ? "border-t border-border" : ""}`}>
                          <span className="w-28 shrink-0 font-medium truncate">{c.service || "—"}</span>
                          <StateBadge state={c.state} />
                          <Link to={`/containers/${c.id}`} className="text-muted hover:text-accent truncate">{c.name}</Link>
                          <span className="ml-auto flex flex-wrap gap-1 justify-end">
                            {(c.ports ?? []).filter((pt) => pt.publicPort).map((pt, j) => (
                              <span key={j} className="font-mono text-xs bg-panel2 rounded px-1.5 py-0.5">{pt.publicPort}→{pt.privatePort}/{pt.type}</span>
                            ))}
                          </span>
                        </div>
                      ))
                    )}
                  </div>
                )}
              </div>
            );
          })
            )}
          </>
        )}
      </div>

      {showNew && <NewProjectModal hosts={hosts} onClose={() => setShowNew(false)} onCreated={onCreated} />}
      {editMeta && <EditProjectModal project={editMeta} hosts={hosts} deployed={projectState(stackBySlug.get(editMeta.slug)).deployed} onClose={() => setEditMeta(null)} onSaved={() => { setEditMeta(null); load(); }} />}
      {secretsFor && <ProjectSecretsModal project={secretsFor} onClose={() => setSecretsFor(null)} />}
      {domainsFor && <ProjectDomainsModal project={domainsFor} onClose={() => setDomainsFor(null)} />}

      {editing && (
        <ProjectEditor
          project={editing}
          composeAvailable={composeAvailable}
          deployed={!!editStack}
          stack={editStack}
          onClose={() => { setEditing(null); load(); }}
          onOutput={(o) => { setOutput(o); load(); }}
        />
      )}

      {output && (
        <div className="fixed inset-0 z-[55] bg-black/60 grid place-items-center p-6" onClick={(e) => { e.stopPropagation(); setOutput(null); }}>
          <div className="card w-[70vw] max-h-[80vh] flex flex-col" onClick={(e) => e.stopPropagation()}>
            <div className="flex items-center gap-3 p-4 border-b border-border">
              <Terminal className={`h-4 w-4 shrink-0 ${output.ok ? "text-ok" : "text-danger"}`} />
              <div className="font-medium">{output.title}</div>
              <span className={`text-xs ${output.ok ? "text-ok" : "text-danger"}`}>{output.ok ? "ok" : "failed"}</span>
              <button className="btn-ghost px-2 py-1.5 ml-auto" onClick={() => setOutput(null)}><X className="h-4 w-4" /></button>
            </div>
            <div className="p-4 overflow-auto"><pre className="text-xs font-mono whitespace-pre-wrap bg-panel2 rounded-lg p-3">{output.text}</pre></div>
          </div>
        </div>
      )}
    </>
  );
}

// NewProjectModal creates a project from a name, optionally importing a .zip.
// SaveAsTemplateModal snapshots an existing project's files into a reusable
// user preset (shows up under New project → Template and on the Templates page).
function SaveAsTemplateModal({ projectId, onClose, onSaved }: { projectId: number; onClose: () => void; onSaved: () => void }) {
  const [name, setName] = useState("");
  const [description, setDescription] = useState("");
  const [busy, setBusy] = useState(false);
  const [err, setErr] = useState("");
  const save = async (e: FormEvent) => {
    e.preventDefault();
    if (!name.trim()) return;
    setBusy(true); setErr("");
    try {
      await api.saveProjectAsTemplate(projectId, name.trim(), description.trim());
      onSaved();
    } catch (e2) {
      setErr(e2 instanceof ApiError ? e2.message : "could not save template");
      setBusy(false);
    }
  };
  return (
    <div className="fixed inset-0 z-[60] bg-black/60 grid place-items-center p-6" onClick={(e) => { e.stopPropagation(); onClose(); }}>
      <form className="card w-full max-w-lg flex flex-col" onClick={(e) => e.stopPropagation()} onSubmit={save}>
        <div className="flex items-center gap-3 p-4 border-b border-border">
          <LayoutTemplate className="h-4 w-4 text-accent" />
          <div className="font-medium">Save as preset</div>
          <button type="button" className="btn-ghost px-2 py-1.5 ml-auto" onClick={onClose}><X className="h-4 w-4" /></button>
        </div>
        <div className="p-4 space-y-3">
          <p className="text-xs text-muted">Snapshots this project’s files as a reusable preset — listed under <b>New project → Template</b> and on the <b>Templates</b> page.</p>
          <label className="block"><span className="label">Preset name</span><input autoFocus className="input" value={name} placeholder="My stack" onChange={(e) => setName(e.target.value)} /></label>
          <label className="block"><span className="label">Description</span><input className="input" value={description} placeholder="What it sets up" onChange={(e) => setDescription(e.target.value)} /></label>
          {err && <p className="text-sm text-danger">{err}</p>}
        </div>
        <div className="flex justify-end gap-2 p-4 border-t border-border">
          <button type="button" className="btn-ghost px-3 py-1.5 text-sm" onClick={onClose}>Cancel</button>
          <button type="submit" className="btn-primary px-3 py-1.5 text-sm disabled:opacity-40" disabled={!name.trim() || busy}>
            {busy ? <Loader2 className="h-4 w-4 animate-spin" /> : <Save className="h-4 w-4" />} Save
          </button>
        </div>
      </form>
    </div>
  );
}

const refKey = (m: { id: string; source: string }) => `${m.source}:${m.id}`;

function dedupeVars(vars: TemplateVariable[]): TemplateVariable[] {
  const seen = new Set<string>();
  const out: TemplateVariable[] = [];
  for (const v of vars) if (!seen.has(v.key)) { seen.add(v.key); out.push(v); }
  return out;
}

// VarFields renders the fill-in form for a preset's / block selection's variables.
function VarFields({ vars, values, onChange }: { vars: TemplateVariable[]; values: Record<string, string>; onChange: (k: string, v: string) => void }) {
  if (!vars.length) return null;
  return (
    <div className="space-y-2 rounded-lg border border-border bg-panel2/40 p-3">
      <div className="flex items-center gap-2 text-xs text-muted"><KeyRound className="h-3.5 w-3.5" /> Variables</div>
      <div className="grid grid-cols-1 sm:grid-cols-2 gap-2">
        {vars.map((v) => (
          <label key={v.key} className="block">
            <span className="label">{v.label}{v.secret ? <span className="text-muted"> (secret)</span> : null}</span>
            <input
              className="input"
              type={v.secret ? "password" : "text"}
              autoComplete={v.secret ? "new-password" : "off"}
              value={values[v.key] ?? ""}
              placeholder={v.default || (v.generate === "password" ? "auto-generated" : "")}
              onChange={(e) => onChange(v.key, e.target.value)}
            />
          </label>
        ))}
      </div>
    </div>
  );
}

// CustomBlockForm lets the user add their own service block to the builder.
function CustomBlockForm({ onClose, onSaved }: { onClose: () => void; onSaved: () => void }) {
  const [name, setName] = useState("");
  const [service, setService] = useState("");
  const [yaml, setYaml] = useState("");
  const [vols, setVols] = useState("");
  const [busy, setBusy] = useState(false);
  const [err, setErr] = useState("");
  const save = async () => {
    if (!name.trim() || !service.trim() || !yaml.trim()) { setErr("name, service key and YAML are required"); return; }
    setBusy(true); setErr("");
    try {
      await api.createServiceBlock({
        name: name.trim(), description: "", service: service.trim(), serviceYaml: yaml,
        volumes: vols.split(",").map((s) => s.trim()).filter(Boolean),
      });
      onSaved();
    } catch (e) {
      setErr(e instanceof ApiError ? e.message : "could not save block");
      setBusy(false);
    }
  };
  return (
    <div className="space-y-2 rounded-lg border border-border bg-panel2/40 p-3">
      <div className="flex items-center gap-2 text-xs font-medium"><Plus className="h-3.5 w-3.5 text-accent" /> Custom service block</div>
      <div className="grid grid-cols-1 sm:grid-cols-2 gap-2">
        <label className="block"><span className="label">Name</span><input className="input" value={name} placeholder="My worker" onChange={(e) => setName(e.target.value)} /></label>
        <label className="block"><span className="label">Service key</span><input className="input font-mono" value={service} placeholder="worker" onChange={(e) => setService(e.target.value)} /></label>
      </div>
      <label className="block">
        <span className="label">Service YAML (indented under <code>services:</code>)</span>
        <textarea className="input font-mono text-xs" rows={5} value={yaml} placeholder={"  worker:\n    image: alpine\n    command: [\"sleep\", \"infinity\"]"} onChange={(e) => setYaml(e.target.value)} />
      </label>
      <label className="block"><span className="label">Named volumes (comma-separated, optional)</span><input className="input font-mono" value={vols} placeholder="workerdata" onChange={(e) => setVols(e.target.value)} /></label>
      {err && <p className="text-sm text-danger">{err}</p>}
      <div className="flex justify-end gap-2">
        <button type="button" className="btn-ghost px-3 py-1.5 text-sm" onClick={onClose}>Cancel</button>
        <button type="button" className="btn-primary px-3 py-1.5 text-sm disabled:opacity-40" disabled={busy} onClick={save}>
          {busy ? <Loader2 className="h-4 w-4 animate-spin" /> : <Save className="h-4 w-4" />} Save block
        </button>
      </div>
    </div>
  );
}

// CustomFragmentForm saves a shared definition (a top-level YAML anchor) for the
// builder. The content is copied literally, so anchors/merge keys are preserved.
function CustomFragmentForm({ onClose, onSaved }: { onClose: () => void; onSaved: () => void }) {
  const [name, setName] = useState("");
  const [content, setContent] = useState("");
  const [busy, setBusy] = useState(false);
  const [err, setErr] = useState("");
  const save = async () => {
    if (!name.trim() || !content.trim()) { setErr("name and YAML are required"); return; }
    setBusy(true); setErr("");
    try {
      await api.createComposeFragment({ name: name.trim(), description: "", content });
      onSaved();
    } catch (e) {
      setErr(e instanceof ApiError ? e.message : "could not save definition");
      setBusy(false);
    }
  };
  return (
    <div className="space-y-2 rounded-lg border border-border bg-panel2/40 p-3">
      <div className="flex items-center gap-2 text-xs font-medium"><Anchor className="h-3.5 w-3.5 text-accent" /> Shared definition</div>
      <label className="block"><span className="label">Name</span><input className="input" value={name} placeholder="Postgres security" onChange={(e) => setName(e.target.value)} /></label>
      <label className="block">
        <span className="label">Top-level YAML (define an anchor with <code>&amp;name</code>)</span>
        <textarea className="input font-mono text-xs" rows={6} value={content} placeholder={"x-pg-common: &pg-common\n  restart: unless-stopped\n  volumes:\n    - ./certs:/certs:ro"} onChange={(e) => setContent(e.target.value)} />
      </label>
      {err && <p className="text-sm text-danger">{err}</p>}
      <div className="flex justify-end gap-2">
        <button type="button" className="btn-ghost px-3 py-1.5 text-sm" onClick={onClose}>Cancel</button>
        <button type="button" className="btn-primary px-3 py-1.5 text-sm disabled:opacity-40" disabled={busy} onClick={save}>
          {busy ? <Loader2 className="h-4 w-4 animate-spin" /> : <Save className="h-4 w-4" />} Save definition
        </button>
      </div>
    </div>
  );
}

type NewMode = "template" | "builder" | "import";
type BuilderTab = "services" | "shared" | "variables";
// One service placed in the builder: a block under a chosen key, plus which
// shared definitions (by refKey) to merge into it via `<<: *anchor`.
interface BuilderInstance { uid: number; block: ServiceBlockMeta; key: string; merge: Record<string, boolean>; }

// dedupeKey makes a service key unique among the ones already used (db, db-2, …).
function dedupeKey(base: string, taken: string[]): string {
  const b = (base || "service").trim() || "service";
  if (!taken.includes(b)) return b;
  for (let i = 2; ; i++) if (!taken.includes(`${b}-${i}`)) return `${b}-${i}`;
}

// HostSelect picks the Docker host a project deploys to. Default is the local
// daemon; remote hosts are listed by name.
function HostSelect({ hosts, value, onChange }: { hosts: Host[]; value: number; onChange: (id: number) => void }) {
  return (
    <label className="block">
      <span className="label flex items-center gap-1.5"><Server className="h-3.5 w-3.5" /> Deploy to host</span>
      <select className="input" value={value} onChange={(e) => onChange(Number(e.target.value))}>
        <option value={0}>Local daemon</option>
        {hosts.filter((h) => h.kind !== "local").map((h) => <option key={h.id} value={h.id}>{h.name}</option>)}
      </select>
      {value !== 0 && (
        <span className="block text-xs text-muted mt-1">
          Remote deploy ships what the host can't see: bind mounts from inside the project folder are copied into volumes there, and{" "}
          <code>build:</code> contexts are uploaded with the build. Binds pointing <em>outside</em> the project folder name paths on the remote
          host and are refused unless you allow host paths below.
        </span>
      )}
    </label>
  );
}

// EditProjectModal changes a project's display name and target host (the slug /
// compose project name stays fixed so deployments remain stable).
function EditProjectModal({ project, hosts, deployed, onClose, onSaved }: { project: Project; hosts: Host[]; deployed: boolean; onClose: () => void; onSaved: () => void }) {
  const dialogs = useDialogs();
  const [name, setName] = useState(project.name);
  const [hostId, setHostId] = useState(project.hostId ?? 0);
  const [allowHostPaths, setAllowHostPaths] = useState(!!project.allowRemoteHostPaths);
  const [busy, setBusy] = useState(false);
  const [err, setErr] = useState("");
  const hostChanged = hostId !== (project.hostId ?? 0);
  const oldHostName = hosts.find((h) => h.id === project.hostId)?.name ?? "the local host";
  const moving = deployed && hostChanged;
  // Default ON: someone changing the host of a deployed project means "move it",
  // not "run a second copy". It is destructive, so the confirm below spells out
  // exactly what goes — unticking it keeps the old behaviour.
  const [tearDown, setTearDown] = useState(true);
  const targetName = hosts.find((h) => h.id === hostId)?.name ?? "the target host";
  // Host paths are a remote-deploy opt-in: on the local host they mean nothing,
  // so moving a project home drops the opt-in (narrowing is always allowed)
  // instead of asking for authority over a host that doesn't need it.
  const sendHostPaths = allowHostPaths && hostId !== 0;
  // Keeping or turning on host paths for a host the opt-in wasn't granted for
  // needs Hosts write on that host — the server refuses it otherwise
  // (GHSA-j64h-39pj-r6jx). Say so before the click, not after.
  const needsHostsWrite = sendHostPaths && (!project.allowRemoteHostPaths || hostChanged);
  const canHosts = useCanWriteOn("hosts", hostId);
  const hostPathsBlocked = needsHostsWrite && canHosts === false;

  const save = async () => {
    const n = name.trim();
    if (!n) { setErr("name is required"); return; }
    // Retargeting a deployed project used to leave the old host running it, so
    // the operator ended up with two live copies and only one of them visible.
    // Now it is a choice, and either answer gets stated before it happens.
    if (moving && !(await dialogs.confirm({
      title: tearDown ? `Move the project off ${oldHostName}?` : "Leave the old copy running?",
      message: tearDown
        ? `${project.name} will be brought DOWN on ${oldHostName} — its containers stop and are removed, and any volumes seeded there for its bind mounts are deleted. Named volumes holding your data are left alone. It is not started on the new host automatically; deploy it when you're ready.`
        : `${project.name} keeps running on ${oldHostName} and this page will only show the new host, so you end up with two live copies. Bring it down there yourself if that isn't what you want.`,
      confirmLabel: tearDown ? "Bring it down and move" : "Change host anyway",
      danger: tearDown,
    }))) return;
    setBusy(true); setErr("");
    try {
      const res = await api.renameProject(project.id, n, hostId, sendHostPaths, moving && tearDown);
      if (res.volumeError) {
        // The stack is down and the project has moved; only the seed cleanup
        // failed. Say so rather than reporting a clean success.
        await dialogs.alert({
          title: "Moved, but some seeded volumes remain",
          message: `The project was brought down on ${oldHostName} and moved, but its seeded volumes could not all be removed: ${res.volumeError}`,
        });
      }
      onSaved();
    }
    catch (e) { setErr(hostPathsRefusal(e, project.allowRemoteHostPaths ? "keep" : "enable", targetName) ?? (e instanceof Error ? e.message : "save failed")); setBusy(false); }
  };
  return (
    <div className="fixed inset-0 z-50 flex items-center justify-center bg-black/50 p-4" onClick={onClose}>
      <div className="card w-full max-w-md p-4 space-y-3" onClick={(e) => e.stopPropagation()}>
        <div className="flex items-center gap-2"><Pencil className="h-4 w-4 text-accent" /><div className="font-medium">Project settings</div>
          <button className="btn-ghost px-2 py-1.5 ml-auto" onClick={onClose}><X className="h-4 w-4" /></button></div>
        <label className="block"><span className="label">Display name</span>
          <input autoFocus className="input" value={name} onChange={(e) => setName(e.target.value)} /></label>
        <div className="text-xs text-muted">Identifier <code className="font-mono">{project.slug}</code> stays fixed.</div>
        {hosts.length > 0 ? <HostSelect hosts={hosts} value={hostId} onChange={setHostId} />
          : <p className="text-xs text-muted">No remote hosts available to you.</p>}
        {moving && (
          <label className="flex items-start gap-2 text-sm rounded-lg border border-warn/40 bg-warn/5 p-2">
            <input type="checkbox" className="mt-1" checked={tearDown} onChange={(e) => setTearDown(e.target.checked)} />
            <span>
              Bring it down on <strong>{oldHostName}</strong> first
              <span className="block text-xs text-muted mt-0.5">
                {tearDown
                  ? "The stack is stopped and removed there, along with the volumes seeded for its bind mounts. Named volumes are kept. This is a move."
                  : "The stack keeps running on the old host while this page shows only the new one — you will have two live copies."}
              </span>
            </span>
          </label>
        )}
        {hostId !== 0 && (
          <label className="flex items-start gap-2 text-sm">
            {/* Checkboxes nested in a label double-fire on click, so this one is
                a plain sibling of its text rather than wrapping it. */}
            <input type="checkbox" className="mt-1" checked={allowHostPaths} onChange={(e) => setAllowHostPaths(e.target.checked)} />
            <span>
              Allow host paths
              <span className="block text-xs text-muted mt-0.5">
                Bind mounts pointing outside the project folder are normally refused on a remote deploy. Enable this to mount them from <strong>{hosts.find((h) => h.id === hostId)?.name ?? "the target host"}</strong>&apos;s own filesystem instead — their contents are whatever exists there, and nothing is copied. Requires the Hosts permission.
              </span>
            </span>
          </label>
        )}
        {hostPathsBlocked && (
          <p className="text-xs text-warn rounded-lg border border-warn/40 bg-warn/5 p-2" role="note">
            {project.allowRemoteHostPaths && hostChanged
              ? <>This project allows host paths. Moving it to <strong>{targetName}</strong> keeps that, which needs write access to <strong>Hosts</strong> on {targetName} — your account doesn&apos;t have it. Untick <em>Allow host paths</em> to move it, or ask an admin.</>
              : <>Allowing host paths on <strong>{targetName}</strong> needs write access to <strong>Hosts</strong> there — your account doesn&apos;t have it. Ask an admin.</>}
          </p>
        )}
        {err && <p className="text-sm text-danger">{err}</p>}
        <div className="flex justify-end gap-2">
          <button className="btn-ghost" onClick={onClose}>Cancel</button>
          <button className="btn-primary" onClick={save} disabled={busy}>{busy ? <Loader2 className="h-4 w-4 animate-spin" /> : <Save className="h-4 w-4" />} Save</button>
        </div>
      </div>
    </div>
  );
}

function NewProjectModal({ hosts, onClose, onCreated }: { hosts: Host[]; onClose: () => void; onCreated: (p: Project) => void }) {
  const dialogs = useDialogs();
  const [name, setName] = useState("");
  const [hostId, setHostId] = useState(0);
  const [mode, setMode] = useState<NewMode>("template");
  const [templates, setTemplates] = useState<ProjectTemplateMeta[]>([]);
  const [blocks, setBlocks] = useState<ServiceBlockMeta[]>([]);
  const [fragments, setFragments] = useState<ComposeFragmentMeta[]>([]);
  const [tplKey, setTplKey] = useState("");                 // "" = empty starter
  const [instances, setInstances] = useState<BuilderInstance[]>([]);
  const [pickedFrags, setPickedFrags] = useState<Record<string, boolean>>({});
  const uidRef = useRef(0);
  const [vars, setVars] = useState<Record<string, string>>({});
  const [file, setFile] = useState<File | null>(null);
  const [customOpen, setCustomOpen] = useState(false);
  const [customFragOpen, setCustomFragOpen] = useState(false);
  // Templates, service blocks and shared definitions apply to every host:
  // saving or deleting one needs Projects write on every host.
  const catalogBlocked = useInstanceWideBlocked("projects");
  const [builderTab, setBuilderTab] = useState<BuilderTab>("services");
  const [busy, setBusy] = useState(false);
  const [err, setErr] = useState("");
  const [preview, setPreview] = useState("");
  const [previewName, setPreviewName] = useState("compose.yml");
  const [previewBusy, setPreviewBusy] = useState(false);
  const [previewErr, setPreviewErr] = useState("");
  const [previewValid, setPreviewValid] = useState<boolean | null>(null);
  const [previewIssue, setPreviewIssue] = useState("");

  const loadCatalog = useCallback(() => {
    api.projectTemplates().then(setTemplates).catch(() => {});
    api.serviceBlocks().then(setBlocks).catch(() => {});
    api.composeFragments().then(setFragments).catch(() => {});
  }, []);
  useEffect(() => loadCatalog(), [loadCatalog]);

  const selectedTpl = templates.find((t) => refKey(t) === tplKey) ?? null;
  const selectedFragments = fragments.filter((f) => pickedFrags[refKey(f)]);
  const activeVars = mode === "template"
    ? (selectedTpl?.variables ?? [])
    : mode === "builder"
      ? dedupeVars(instances.flatMap((i) => i.block.variables ?? []))
      : [];

  const setVar = (k: string, v: string) => setVars((prev) => ({ ...prev, [k]: v }));

  const addInstance = (b: ServiceBlockMeta) =>
    setInstances((cur) => [...cur, { uid: ++uidRef.current, block: b, key: dedupeKey(b.service, cur.map((i) => i.key)), merge: {} }]);
  const removeInstance = (uid: number) => setInstances((cur) => cur.filter((i) => i.uid !== uid));
  const setInstanceKey = (uid: number, key: string) => setInstances((cur) => cur.map((i) => (i.uid === uid ? { ...i, key } : i)));
  const toggleMerge = (uid: number, rk: string) => setInstances((cur) => cur.map((i) => (i.uid === uid ? { ...i, merge: { ...i.merge, [rk]: !i.merge[rk] } } : i)));
  // Map each instance's merged fragment refKeys back to refs for the API payload.
  const instancePayload = () => instances.map((i) => ({
    block: { id: i.block.id, source: i.block.source } as TemplateRef,
    key: i.key.trim(),
    merge: selectedFragments.filter((f) => i.merge[refKey(f)]).map((f): TemplateRef => ({ id: f.id, source: f.source })),
  }));
  // Service keys must be non-empty and unique, or two instances collide into one
  // compose service (a blank key falls back to the block's default key server-side).
  const trimmedKeys = instances.map((i) => i.key.trim());
  const dupKeys = new Set(trimmedKeys.filter((k, idx) => k !== "" && trimmedKeys.indexOf(k) !== idx));
  const keyInvalid = (key: string) => { const k = key.trim(); return !k || dupKeys.has(k); };
  const keysOk = instances.every((i) => !keyInvalid(i.key));

  // Live read-only preview of the compose.yml the current selection would seed.
  // Shown for a chosen preset or a non-empty builder selection; debounced so it
  // doesn't fire on every keystroke. Generated secrets vary per call — that's
  // fine for an illustrative preview.
  const showPreview = (mode === "template" && !!selectedTpl) || (mode === "builder" && (instances.length > 0 || selectedFragments.length > 0));
  useEffect(() => {
    if (!showPreview) { setPreview(""); setPreviewErr(""); setPreviewBusy(false); setPreviewValid(null); setPreviewIssue(""); return; }
    const variables = Object.fromEntries(activeVars.map((v) => [v.key, vars[v.key] ?? ""]));
    const opts = mode === "builder"
      ? {
          name: name || "preview",
          instances: instancePayload(),
          fragments: selectedFragments.map((f): TemplateRef => ({ id: f.id, source: f.source })),
          variables,
        }
      : { name: name || "preview", template: { id: selectedTpl!.id, source: selectedTpl!.source }, variables };
    let cancelled = false;
    setPreviewBusy(true);
    setPreviewValid(null); setPreviewIssue(""); // clear the stale chip/banner while the new preview loads
    const t = setTimeout(() => {
      api.previewTemplate(opts).then((r) => {
        if (cancelled) return;
        // Prefer the compose entry file; user-saved snapshots may name it
        // compose.yaml / docker-compose.yml, so match those too before falling back.
        const compose = r.files.find((f) => /^(docker-)?compose\.ya?ml$/i.test(f.path)) ?? r.files[0];
        setPreview(compose?.content ?? ""); setPreviewName(compose?.path ?? "compose.yml"); setPreviewErr("");
        setPreviewValid(r.valid ?? null);
        setPreviewIssue(r.valid === false ? (r.error ?? "invalid compose") : (r.warnings?.length ? r.warnings.join(" · ") : ""));
      }).catch((e) => { if (!cancelled) { setPreview(""); setPreviewErr(e instanceof ApiError ? e.message : "preview failed"); setPreviewValid(null); setPreviewIssue(""); } })
        .finally(() => { if (!cancelled) setPreviewBusy(false); });
    }, 350);
    return () => { cancelled = true; clearTimeout(t); };
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [showPreview, mode, tplKey, instances, pickedFrags, vars, name, fragments, templates]);

  const deleteItem = async (kind: "template" | "block" | "fragment", id: string, label: string) => {
    if (!(await dialogs.confirm({ title: `Delete ${kind}`, message: <>Delete <code className="font-mono text-text">{label}</code>?</>, danger: true, confirmLabel: "Delete" }))) return;
    try {
      if (kind === "template") await api.deleteProjectTemplate(id);
      else if (kind === "fragment") await api.deleteComposeFragment(id);
      else await api.deleteServiceBlock(id);
      loadCatalog();
    } catch (e) {
      await dialogs.alert({ title: "Could not delete", message: e instanceof ApiError ? e.message : "failed" });
    }
  };

  const submit = async (e: FormEvent) => {
    e.preventDefault();
    const n = name.trim();
    if (!n) return;
    setBusy(true); setErr("");
    try {
      // Only send the variables that belong to the active selection, so values
      // typed under another template/block don't leak into this create call.
      const variables = Object.fromEntries(activeVars.map((v) => [v.key, vars[v.key] ?? ""]));
      let r: { id: number; slug: string };
      if (mode === "import" && file) {
        r = await api.importProject(n, file);
        if (hostId) await api.renameProject(r.id, n, hostId); // import endpoint has no host param
      } else if (mode === "builder" && (instances.length || selectedFragments.length)) r = await api.createProject(n, { hostId, instances: instancePayload(), fragments: selectedFragments.map((f): TemplateRef => ({ id: f.id, source: f.source })), variables });
      else if (mode === "template" && selectedTpl) r = await api.createProject(n, { hostId, template: { id: selectedTpl.id, source: selectedTpl.source }, variables });
      else r = await api.createProject(n, { hostId });
      const host = hosts.find((h) => h.id === hostId);
      onCreated({ id: r.id, name: n, slug: r.slug, composeFile: "compose.yml", hostId, hostName: host?.name, lastDeployedProfiles: [], createdBy: "", createdAt: "", updatedAt: "" });
    } catch (e2) {
      setErr(e2 instanceof ApiError ? e2.message : "could not create project");
      setBusy(false);
    }
  };

  const tab = (m: NewMode, icon: ReactNode, label: string) => (
    <button type="button" onClick={() => { setMode(m); setVars({}); setErr(""); }}
      className={clsx("flex items-center gap-2 px-3 py-1.5 text-sm rounded-lg border", mode === m ? "border-accent bg-accent/10 text-text" : "border-border text-muted hover:text-text")}>
      {icon} {label}
    </button>
  );

  const canSubmit = !!name.trim() && !busy && (mode === "import" ? !!file : mode === "builder" ? ((instances.length > 0 || selectedFragments.length > 0) && keysOk) : true);

  // Inner segmented control for the builder (Services / Shared / Variables).
  const subTab = (key: BuilderTab, icon: ReactNode, label: string, count: number) => (
    <button type="button" onClick={() => setBuilderTab(key)}
      className={clsx("flex-1 flex items-center justify-center gap-1.5 px-2 py-1.5 rounded-md text-sm", builderTab === key ? "bg-panel text-text shadow-sm" : "text-muted hover:text-text")}>
      {icon} {label}{count > 0 ? <span className="text-[10px] bg-accent/20 text-accent rounded-full px-1.5 leading-4">{count}</span> : null}
    </button>
  );

  return (
    <div className="fixed inset-0 z-[55] bg-black/60 grid place-items-center p-6" onClick={(e) => { e.stopPropagation(); onClose(); }}>
      <form className={clsx("card flex flex-col max-h-[90vh]", showPreview ? "w-[92vw] max-w-[1500px]" : "w-full max-w-2xl")} onClick={(e) => e.stopPropagation()} onSubmit={submit}>
        <div className="flex items-center gap-3 p-4 border-b border-border">
          <FolderGit2 className="h-4 w-4 text-accent" />
          <div className="font-medium">New project</div>
          <button type="button" className="btn-ghost px-2 py-1.5 ml-auto" onClick={onClose}><X className="h-4 w-4" /></button>
        </div>
        <div className="flex-1 flex min-h-0">
        <div className="flex-1 min-w-0 p-4 space-y-3 overflow-y-auto">
          <label className="block">
            <span className="label">Project name</span>
            <input autoFocus className="input" value={name} placeholder="My app" onChange={(e) => setName(e.target.value)} />
          </label>

          {hosts.length > 0 && <HostSelect hosts={hosts} value={hostId} onChange={setHostId} />}

          <div className="flex flex-wrap gap-2">
            {tab("template", <LayoutTemplate className="h-4 w-4" />, "Template")}
            {tab("builder", <Puzzle className="h-4 w-4" />, "Builder")}
            {tab("import", <Upload className="h-4 w-4" />, "Import .zip")}
          </div>

          {mode === "template" && (
            <div className="space-y-1.5">
              <button type="button" onClick={() => setTplKey("")}
                className={clsx("w-full text-left px-3 py-2 rounded-lg border text-sm", tplKey === "" ? "border-accent bg-accent/10" : "border-border hover:bg-panel2/50")}>
                <span className="font-medium">Empty</span> <span className="text-muted">— starter compose.yml</span>
              </button>
              {templates.map((t) => (
                <div key={refKey(t)} className={clsx("flex items-start gap-2 px-3 py-2 rounded-lg border", refKey(t) === tplKey ? "border-accent bg-accent/10" : "border-border")}>
                  <button type="button" className="flex-1 text-left" onClick={() => { setTplKey(refKey(t)); setVars({}); }}>
                    <div className="text-sm font-medium flex items-center gap-2">
                      {t.name}
                      {t.source === "user" && <span className="text-[10px] uppercase tracking-wide text-muted border border-border rounded px-1">yours</span>}
                    </div>
                    <div className="text-xs text-muted">{t.description}</div>
                  </button>
                  {t.deletable && <button type="button" className="btn-ghost px-2 py-1 text-danger disabled:opacity-40" {...gated(catalogBlocked, "projects", "Delete template")} onClick={() => deleteItem("template", t.id, t.name)}><Trash2 className="h-3.5 w-3.5" /></button>}
                </div>
              ))}
            </div>
          )}

          {mode === "builder" && (
            <div className="space-y-3">
              <div className="flex gap-1 rounded-lg bg-panel2/50 p-0.5">
                {subTab("services", <Puzzle className="h-3.5 w-3.5" />, "Services", instances.length)}
                {subTab("shared", <Anchor className="h-3.5 w-3.5" />, "Shared defs", selectedFragments.length)}
                {subTab("variables", <KeyRound className="h-3.5 w-3.5" />, "Variables", activeVars.length)}
              </div>

              {builderTab === "services" && (
                <div className="space-y-3">
                  {/* Added service instances — add a block twice for a cluster. */}
                  {instances.length > 0 && (
                    <div className="space-y-1.5">
                      {instances.map((i) => (
                        <div key={i.uid} className="rounded-lg border border-accent/40 bg-accent/5 px-3 py-2 space-y-1.5">
                          <div className="flex items-center gap-2">
                            <span className="text-xs text-muted shrink-0 truncate max-w-[8rem]" title={i.block.name}>{i.block.name}</span>
                            <input className={clsx("input font-mono py-1 text-xs", keyInvalid(i.key) && "border-danger")} value={i.key} placeholder="service key" onChange={(e) => setInstanceKey(i.uid, e.target.value)} />
                            <button type="button" className="btn-ghost px-1.5 py-1 text-danger ml-auto" title="Remove" onClick={() => removeInstance(i.uid)}><Trash2 className="h-3.5 w-3.5" /></button>
                          </div>
                          {selectedFragments.length > 0 && (
                            <div className="flex items-center gap-1.5 flex-wrap text-xs">
                              <span className="text-muted">Merge:</span>
                              {selectedFragments.map((f) => {
                                const on = !!i.merge[refKey(f)];
                                return (
                                  <button type="button" key={refKey(f)} onClick={() => toggleMerge(i.uid, refKey(f))}
                                    className={clsx("rounded px-1.5 py-0.5 border font-mono", on ? "border-accent bg-accent/15 text-accent" : "border-border text-muted hover:text-text")}>
                                    {on ? "<<: *" : ""}{f.name}
                                  </button>
                                );
                              })}
                            </div>
                          )}
                        </div>
                      ))}
                      {!keysOk && <p className="text-[11px] text-danger">Service keys must be unique and non-empty.</p>}
                    </div>
                  )}

                  {/* Palette: click to add an instance (again for a cluster). */}
                  <div className="text-xs text-muted">Add a service{instances.length > 0 ? " (again for a cluster)" : ""} — they merge into one <code>compose.yml</code> you can edit afterwards.</div>
                  <div className="grid grid-cols-1 sm:grid-cols-2 gap-2">
                    {blocks.map((b) => (
                      <button type="button" key={refKey(b)} className="rounded-lg border border-border px-3 py-2 text-left hover:bg-panel2/50" onClick={() => addInstance(b)}>
                        <div className="text-sm font-medium flex items-center gap-2">
                          <Plus className="h-3.5 w-3.5 text-accent shrink-0" />{b.name}
                          {b.source === "user" && <span className="text-[10px] uppercase tracking-wide text-muted border border-border rounded px-1">yours</span>}
                        </div>
                        <div className="text-xs text-muted">{b.description}</div>
                      </button>
                    ))}
                  </div>
                  {customOpen
                    ? <CustomBlockForm onClose={() => setCustomOpen(false)} onSaved={() => { setCustomOpen(false); loadCatalog(); }} />
                    : <button type="button" className="btn-ghost px-3 py-1.5 text-sm disabled:opacity-40" {...gated(catalogBlocked, "projects")} onClick={() => setCustomOpen(true)}><Plus className="h-4 w-4" /> Custom service…</button>}
                </div>
              )}

              {builderTab === "shared" && (
                <div className="space-y-2">
                  <div className="flex items-start gap-2 text-xs text-muted">
                    <Anchor className="h-3.5 w-3.5 mt-0.5 shrink-0" /> <span>Include top-level YAML anchors here, then tick <strong>Merge</strong> on each service (in the <strong>Services</strong> tab) to inject <code>{"<<: *name"}</code>.</span>
                  </div>
                  {fragments.length > 0 && (
                    <div className="grid grid-cols-1 sm:grid-cols-2 gap-2">
                      {fragments.map((f) => {
                        const on = !!pickedFrags[refKey(f)];
                        return (
                          <div key={refKey(f)} className={clsx("rounded-lg border px-3 py-2", on ? "border-accent bg-accent/10" : "border-border")}>
                            <div className="flex items-start gap-2">
                              <button type="button" className="flex-1 text-left" onClick={() => setPickedFrags((p) => ({ ...p, [refKey(f)]: !on }))}>
                                <div className="text-sm font-medium flex items-center gap-2">
                                  {f.name}
                                  {on && <CheckCircle2 className="h-3.5 w-3.5 text-accent" />}
                                  {f.source === "user" && <span className="text-[10px] uppercase tracking-wide text-muted border border-border rounded px-1">yours</span>}
                                </div>
                                <div className="text-xs text-muted">{f.description}</div>
                              </button>
                              {f.deletable && <button type="button" className="btn-ghost px-1.5 py-1 text-danger disabled:opacity-40" {...gated(catalogBlocked, "projects", "Delete definition")} onClick={() => deleteItem("fragment", f.id, f.name)}><Trash2 className="h-3.5 w-3.5" /></button>}
                            </div>
                          </div>
                        );
                      })}
                    </div>
                  )}
                  {customFragOpen
                    ? <CustomFragmentForm onClose={() => setCustomFragOpen(false)} onSaved={() => { setCustomFragOpen(false); loadCatalog(); }} />
                    : <button type="button" className="btn-ghost px-3 py-1.5 text-sm disabled:opacity-40" {...gated(catalogBlocked, "projects")} onClick={() => setCustomFragOpen(true)}><Plus className="h-4 w-4" /> Custom definition…</button>}
                </div>
              )}

              {builderTab === "variables" && (
                activeVars.length > 0
                  ? <VarFields vars={activeVars} values={vars} onChange={setVar} />
                  : <p className="text-xs text-muted py-2">No variables — the selected services don’t declare any.</p>
              )}
            </div>
          )}

          {mode === "import" && (
            <label className="block">
              <span className="label">Project archive (.zip)</span>
              <input type="file" accept=".zip,application/zip" className="input py-1.5" onChange={(e) => setFile(e.target.files?.[0] ?? null)} />
              {file && <span className="text-xs text-muted">Will import {file.name}</span>}
            </label>
          )}

          {mode === "template" && <VarFields vars={activeVars} values={vars} onChange={setVar} />}
          {err && <p className="text-sm text-danger">{err}</p>}
        </div>
        {showPreview && (
          <div className="hidden md:flex w-[42%] shrink-0 border-l border-border flex-col min-h-0">
            <div className="flex items-center gap-2 px-3 py-2 border-b border-border text-xs text-muted">
              <Eye className="h-3.5 w-3.5" /> Preview — <span className="font-mono">{previewName}</span>
              <span className="ml-auto flex items-center gap-1">
                {previewBusy ? <Loader2 className="h-3 w-3 animate-spin" />
                  : previewValid === true && !previewIssue ? <><CheckCircle2 className="h-3 w-3 text-ok" /><span className="text-ok">valid</span></>
                  : previewValid === true ? <><AlertTriangle className="h-3 w-3 text-warn" /><span className="text-warn">warnings</span></>
                  : previewValid === false ? <><AlertCircle className="h-3 w-3 text-danger" /><span className="text-danger">invalid</span></>
                  : null}
              </span>
            </div>
            {previewIssue && (
              <div className={clsx("px-3 py-1.5 text-[11px] border-b border-border", previewValid === false ? "text-danger bg-danger/10" : "text-warn bg-warn/10")}>{previewIssue}</div>
            )}
            <div className="flex-1 overflow-auto p-3 bg-panel2/40">
              {previewErr
                ? <p className="text-xs text-danger">{previewErr}</p>
                : <pre className="text-xs font-mono whitespace-pre text-text/90">{preview || "…"}</pre>}
            </div>
          </div>
        )}
        </div>
        <div className="flex justify-end gap-2 p-4 border-t border-border">
          <button type="button" className="btn-ghost px-3 py-1.5 text-sm" onClick={onClose}>Cancel</button>
          <button type="submit" className="btn-primary px-3 py-1.5 text-sm disabled:opacity-40" disabled={!canSubmit}>
            {busy ? <Loader2 className="h-4 w-4 animate-spin" /> : <Plus className="h-4 w-4" />} {mode === "import" ? "Import" : "Create"}
          </button>
        </div>
      </form>
    </div>
  );
}

// ProjectEditor is a multi-file editor over the project folder.
export function ProjectEditor({ project, composeAvailable, deployed, stack, onClose, onOutput }: {
  project: Project; composeAvailable: boolean; deployed: boolean; stack?: Stack; onClose: () => void; onOutput: (o: Output) => void;
}) {
  const [files, setFiles] = useState<ProjectFile[] | null>(null);
  const [active, setActive] = useState<string>("");
  const [draft, setDraft] = useState("");
  // Set by every keystroke in the editor; cleared when a save starts and when a
  // file is opened. Read by the reload after a save (#398).
  const typedSinceSave = useRef(false);
  const onEdit = (v: string) => { typedSinceSave.current = true; setDraft(v); };
  const [busy, setBusy] = useState("");
  // A preset applies to every host: saving one needs Projects write everywhere.
  const presetBlocked = useInstanceWideBlocked("projects");
  const [profiles, setProfiles] = useState<string[]>([]);
  const [selectedProfiles, setSelectedProfiles] = useState<string[]>(() => getPref<string[]>(`projects.profiles.${project.slug}`, []));
  // Seeded from the project prop, then updated locally right after a
  // successful deploy — `project` itself doesn't refresh while this editor
  // stays open (the parent's `editing` state isn't re-synced from `load()`),
  // so without this the "Deployed with" badge would show stale data until the
  // editor is closed and reopened.
  const [deployedProfiles, setDeployedProfiles] = useState<string[]>(project.lastDeployedProfiles);
  const [collapsedDirs, setCollapsedDirs] = useState<Set<string>>(new Set());
  const [currentDir, setCurrentDir] = useState(""); // where New file/folder land
  const [liveVal, setLiveVal] = useState<"idle" | "checking" | "ok" | "warning" | "error">("idle");
  const [serverCheck, setServerCheck] = useState<ServerCheck>(null);
  const [summary, setSummary] = useState<ComposeModel | null>(null);
  const [deployPreview, setDeployPreview] = useState<DeployPreview | null>(null);
  const [showHistory, setShowHistory] = useState(false);
  const [showSecrets, setShowSecrets] = useState(false);
  const [saveTpl, setSaveTpl] = useState(false);
  const valSeq = useRef(0);
  const dialogs = useDialogs();
  const uploadRef = useRef<HTMLInputElement>(null);

  const dirOf = (path: string) => (path.includes("/") ? path.slice(0, path.lastIndexOf("/")) : "");

  useEffect(() => { api.projectProfiles(project.id).then((r) => setProfiles(r.profiles)).catch(() => {}); }, [project.id]);

  // Live validation: compose files are checked with `docker compose config` and
  // Dockerfiles with `docker build --check`, both over the *unsaved* buffer (no
  // save required). Results render as inline diagnostics in the editor; the chip
  // shows the overall status. Validation is a property of those files, so it
  // only runs while one of them is open.
  const composeFileName = project.composeFile || "compose.yml";
  const onComposeFile = isComposeFile(active, composeFileName);
  const onDockerfileActive = !onComposeFile && isDockerfile(active);
  // Switching files clears the previous file's diagnostics immediately (the
  // debounced re-check below would otherwise leave them hanging for ~1s).
  useEffect(() => { setServerCheck(null); setLiveVal("idle"); }, [active]);
  useEffect(() => {
    if (!composeAvailable || (!onComposeFile && !onDockerfileActive)) {
      setLiveVal("idle"); setServerCheck(null);
      return;
    }
    const seq = ++valSeq.current;
    const stale = () => seq !== valSeq.current;
    const t = setTimeout(() => {
      setLiveVal("checking");
      if (onDockerfileActive) {
        api.checkDockerfile(project.id, draft)
          .then((r) => { if (stale()) return;
            if (r.unavailable) { setLiveVal("idle"); setServerCheck(null); return; }
            setServerCheck({ kind: "dockerfile", output: r.output });
            setLiveVal(r.level);
          })
          .catch(() => { if (!stale()) { setLiveVal("idle"); setServerCheck(null); } });
      } else {
        api.validateProject(project.id, { name: active, content: draft })
          .then((r) => { if (stale()) return;
            if (r.unavailable) { setLiveVal("idle"); setServerCheck(null); return; }
            if (!r.valid) { setServerCheck({ kind: "compose", error: r.error }); setLiveVal("error"); }
            else { setServerCheck({ kind: "compose", warnings: r.warnings }); setLiveVal(r.warnings?.length ? "warning" : "ok"); }
          })
          .catch(() => { if (!stale()) { setLiveVal("idle"); setServerCheck(null); } });
      }
    }, onDockerfileActive ? 1200 : 800);
    return () => clearTimeout(t);
  }, [active, draft, composeAvailable, project.id, onComposeFile, onDockerfileActive]);
  const toggleProfile = (p: string) => setSelectedProfiles((s) => {
    const next = s.includes(p) ? s.filter((x) => x !== p) : [...s, p];
    setPref(`projects.profiles.${project.slug}`, next);
    return next;
  });
  const toggleDir = (path: string) => setCollapsedDirs((s) => { const n = new Set(s); n.has(path) ? n.delete(path) : n.add(path); return n; });
  // Entering a folder selects it as the target and ensures it's expanded, so a
  // new file created in it is actually visible.
  const enterDir = (path: string) => {
    setCurrentDir(path);
    setCollapsedDirs((s) => { if (!s.has(path)) return s; const n = new Set(s); n.delete(path); return n; });
  };

  // A file missing from the list (it vanished during a save, and what was typed
  // into it is kept) is unsaved whatever the draft holds, empty included.
  const activeFile = files?.find((f) => f.name === active);
  const original = activeFile?.content ?? "";
  const dirty = files != null && active !== "" && (!activeFile || draft !== original);

  // afterSave names the file a save just wrote. The reload that follows must
  // not replace what was typed while the save was in flight (#398): it shows
  // the server's copy of that file only when nothing was typed into it since
  // the save started (typedSinceSave), and otherwise leaves the draft alone
  // (the file then shows as unsaved, which it is). A file opened during the
  // save stays open.
  const loadFiles = useCallback((select?: string, afterSave?: { name: string }) => {
    return api.projectFiles(project.id).then((fs) => {
      setFiles(fs);
      setActive((cur) => {
        const want = select ?? cur;
        const pick = fs.find((f) => !f.isDir && f.name === want) ?? fs.find((f) => f.name === "compose.yml") ?? fs.find((f) => !f.isDir);
        // After a save, the open file may be gone (deleted in another tab):
        // what was typed into it since the save started stays, under its own
        // name, as an unsaved new file (the next Save recreates it); with
        // nothing typed the fallback file opens with its own content — never
        // with the vanished file's text, which Save would write over it.
        const fellBack = !!afterSave && pick?.name !== cur;
        if (fellBack && cur !== "" && typedSinceSave.current) return cur;
        if (pick) {
          if (!afterSave || fellBack) setDraft(pick.content);
          else if (pick.name === afterSave.name && !typedSinceSave.current) setDraft(pick.content);
        }
        return pick?.name ?? "";
      });
      return fs;
    }).catch(() => { setFiles([]); return [] as ProjectFile[]; });
  }, [project.id]);
  useEffect(() => { loadFiles(); }, [loadFiles]);

  const select = async (name: string) => {
    if (name === active) return;
    if (dirty && !(await dialogs.confirm({ title: "Discard unsaved changes?", message: "This file has unsaved edits.", danger: true, confirmLabel: "Discard" }))) return;
    setActive(name);
    setCurrentDir(dirOf(name)); // new files land next to the one you opened
    typedSinceSave.current = false;
    setDraft(files?.find((x) => x.name === name)?.content ?? "");
  };

  const save = async () => {
    setBusy("save");
    // Nothing typed into the open file since this point means the reload may
    // show the server's copy; anything typed (even back to the original text)
    // is kept. Opening a file clears it too: its text then came from the list,
    // not from the keyboard.
    typedSinceSave.current = false;
    const name = active, text = draft;
    // No select on the reload: a file opened during the save stays open.
    try { await api.writeProjectFile(project.id, name, text); await loadFiles(undefined, { name }); }
    catch (e) { dialogs.alert({ title: "Save failed", message: e instanceof Error ? e.message : "unknown error" }); }
    finally { setBusy(""); }
  };

  const addFile = async () => {
    const name = await dialogs.prompt({ title: "New file", label: currentDir ? `File name (in ${currentDir}/)` : "File name", placeholder: "nginx.conf or scripts/init.sh" });
    if (!name) return;
    const full = currentDir ? `${currentDir}/${name}` : name;
    setBusy("add");
    try { await api.writeProjectFile(project.id, full, ""); loadFiles(full); }
    catch (e) { dialogs.alert({ title: "Could not add file", message: e instanceof Error ? e.message : "unknown error" }); }
    finally { setBusy(""); }
  };

  const addDir = async () => {
    const name = await dialogs.prompt({ title: "New folder", label: currentDir ? `Folder name (in ${currentDir}/)` : "Folder name", placeholder: "config" });
    if (!name) return;
    const full = currentDir ? `${currentDir}/${name}` : name;
    setBusy("dir");
    try { await api.makeProjectDir(project.id, full); setCurrentDir(full); loadFiles(); }
    catch (e) { dialogs.alert({ title: "Could not create folder", message: e instanceof Error ? e.message : "unknown error" }); }
    finally { setBusy(""); }
  };

  const removeEntry = async (f: { name: string; isDir?: boolean }) => {
    if (!(await dialogs.confirm({ title: `Delete ${f.isDir ? "folder" : "file"}`, message: <>Really delete <code className="font-mono text-text">{f.name}</code>?</>, danger: true, confirmLabel: "Delete" }))) return;
    setBusy("del");
    try {
      await api.deleteProjectFile(project.id, f.name);
      const fs = await loadFiles(f.name === active ? undefined : active);
      // Offer to delete the whole project once it has no editable files left.
      if (!fs.some((x) => !x.isDir)) {
        if (await dialogs.confirm({ title: "Delete project?", message: "That was the last file — this project is now empty. Delete the whole project?", danger: true, confirmLabel: "Delete project" })) {
          const alsoVolumes = await confirmSeedVolumeCleanup(dialogs, project);
          setBusy("delproj");
          try {
            const r = await api.deleteProject(project.id, false, alsoVolumes);
            if (r.volumeError) dialogs.alert({ title: "Project deleted, volumes not", message: r.volumeError });
            onClose();
          }
          catch (e) { dialogs.alert({ title: "Could not delete project", message: e instanceof ApiError ? e.message : e instanceof Error ? e.message : "unknown error" }); }
        }
      }
    } catch (e) {
      dialogs.alert({ title: "Delete failed", message: e instanceof Error ? e.message : "unknown error (folders must be empty)" });
    } finally { setBusy(""); }
  };

  const upload = async (file: File) => {
    const full = currentDir ? `${currentDir}/${file.name}` : file.name;
    setBusy("upload");
    // Raw octet-stream upload preserves bytes for binary/data files (and works
    // for text too). loadFiles re-reads, so a text file becomes editable.
    try { await api.uploadProjectFile(project.id, full, file); loadFiles(full); }
    catch (e) { dialogs.alert({ title: "Upload failed", message: e instanceof Error ? e.message : "unknown error" }); }
    finally { setBusy(""); if (uploadRef.current) uploadRef.current.value = ""; }
  };

  // downloadActive saves the currently-selected file: binary/too-large files
  // stream from the server (raw bytes), text files download the in-memory draft.
  const downloadActive = () => {
    if (activeFile?.binary || activeFile?.tooLarge) {
      const a = document.createElement("a");
      a.href = api.projectFileDownloadUrl(project.id, active);
      a.click();
    } else {
      downloadText(active, draft);
    }
  };

  const runCompose = async (kind: Kind, opts?: { pull?: boolean }) => {
    if (kind === "down" && !(await confirmDown(dialogs, project.name))) return;
    if (dirty && !(await dialogs.confirm({ title: "Unsaved changes", message: "Continue with the last saved files?", confirmLabel: "Continue" }))) return;
    setBusy(kind);
    try {
      const r = kind === "deploy" ? await deployProjectWithPolicyGate(project.id, selectedProfiles, dialogs, opts) : kind === "down" ? await api.downProject(project.id) : await api.restartProject(project.id);
      if (kind === "deploy" && r.ok) setDeployedProfiles(selectedProfiles);
      onOutput({ title: `${project.name} — ${kind}`, text: composeOutputText(r), ok: r.ok });
    } catch (e) {
      onOutput({ title: `${project.name} — ${kind}`, text: e instanceof Error ? e.message : "failed", ok: false });
    } finally { setBusy(""); }
  };

  // openSummary fetches the resolved compose model and shows the overview modal.
  const openSummary = async () => {
    setBusy("summary");
    try {
      const r = await api.projectSummary(project.id, active ? { name: active, content: draft } : undefined);
      if (r.ok && r.model) setSummary(r.model);
      else onOutput({ title: `${project.name} — summary`, text: r.error || "could not parse compose", ok: false });
    } catch (e) {
      onOutput({ title: `${project.name} — summary`, text: e instanceof Error ? e.message : "failed", ok: false });
    } finally { setBusy(""); }
  };

  // showResolved displays the fully-resolved compose (anchors/interpolation/
  // extends flattened — what `up` actually deploys) in the output panel.
  const showResolved = async () => {
    setBusy("resolve");
    try {
      const r = await api.resolveProject(project.id, active ? { name: active, content: draft } : undefined);
      onOutput({ title: `${project.name} — resolved compose`, text: r.ok ? (r.config || "(empty)") : (r.error || "failed"), ok: r.ok });
    } catch (e) {
      onOutput({ title: `${project.name} — resolved compose`, text: e instanceof Error ? e.message : "failed", ok: false });
    } finally { setBusy(""); }
  };

  // showPreview fetches what a deploy would actually change — services
  // added/recreated/left alone, plus (for anything already running)
  // image/digest/env/ports/volumes/networks/restart/resources/healthcheck
  // differences — and shows it before the operator commits to Deploy.
  const showPreview = async () => {
    // Preview reads the compose file from disk, exactly like Deploy does —
    // an unsaved edit in the buffer below is invisible to it until Save.
    // Deploy/Down/Restart already warn about this (see runCompose); Preview
    // silently showing the stale on-disk file was the same trap without the
    // warning.
    if (dirty && !(await dialogs.confirm({ title: "Unsaved changes", message: "Preview reflects the last SAVED files, not what's in the editor. Continue?", confirmLabel: "Continue" }))) return;
    setBusy("preview");
    try {
      const r = await api.previewProject(project.id);
      setDeployPreview(r);
    } catch (e) {
      onOutput({ title: `${project.name} — deploy preview`, text: e instanceof Error ? e.message : "failed", ok: false });
    } finally { setBusy(""); }
  };

  return (
    <div className="fixed inset-0 z-50 bg-black/60 grid place-items-center p-6" onClick={(e) => { e.stopPropagation(); onClose(); }}>
      <div className="card relative w-[92vw] h-[90vh] flex flex-col" onClick={(e) => e.stopPropagation()}>
        {busy === "delproj" && (
          <div className="absolute inset-0 z-10 bg-bg/70 grid place-items-center rounded-xl">
            <div className="flex items-center gap-2 text-sm text-muted"><Loader2 className="h-4 w-4 animate-spin" /> Deleting project…</div>
          </div>
        )}
        <div className="flex items-center gap-3 p-4 border-b border-border">
          <FolderGit2 className="h-4 w-4 text-accent shrink-0" />
          <div className="min-w-0">
            <div className="font-medium truncate">{project.name}</div>
            <div className="text-xs text-muted font-mono">{project.slug}</div>
          </div>
          <div className="flex items-center gap-1 ml-auto">
            <button className="btn-ghost px-2 h-8 disabled:opacity-40" {...gated(presetBlocked, "projects", "Save as preset")} onClick={() => setSaveTpl(true)}><LayoutTemplate className="h-4 w-4" /></button>
            <button className="btn-ghost px-2 h-8" title="Secrets" onClick={() => setShowSecrets(true)}><Lock className="h-4 w-4" /></button>
            <a className="btn-ghost px-2 h-8" title="Download project as .zip" href={api.projectDownloadUrl(project.id)}><Download className="h-4 w-4" /></a>
            <button className="btn-ghost px-3 h-8 text-sm disabled:opacity-40" disabled={!composeAvailable || busy === "preview"} onClick={showPreview} title="See what a deploy would change before running it">
              {busy === "preview" ? <Loader2 className="h-4 w-4 animate-spin" /> : <GitCompare className="h-4 w-4" />} Preview
            </button>
            <button className="btn-ghost px-3 h-8 text-sm disabled:opacity-40" onClick={() => setShowHistory(true)} title="Deploy history — diff or restore an earlier revision">
              <History className="h-4 w-4" /> History
            </button>
            <button className="btn-primary px-3 h-8 text-sm disabled:opacity-40" disabled={!composeAvailable || busy === "deploy"} onClick={() => runCompose("deploy")} title={composeAvailable ? "docker compose up -d" : "docker compose CLI not available"}>
              {busy === "deploy" ? <Loader2 className="h-4 w-4 animate-spin" /> : <Rocket className="h-4 w-4" />} {deployed ? "Redeploy" : "Deploy"}
            </button>
            <button className="btn-ghost px-3 h-8 text-sm disabled:opacity-40" disabled={!composeAvailable || !deployed || busy === "down"} onClick={() => runCompose("down")} title={deployed ? "docker compose down" : "not deployed"}>Down</button>
            <button className="btn-ghost px-2 h-8" onClick={onClose}><X className="h-4 w-4" /></button>
          </div>
        </div>

        {profiles.length > 0 && (
          <div className="border-b border-border text-xs">
            <div className="flex items-center gap-2 px-4 py-2 flex-wrap">
              <span className="text-muted">Profiles:</span>
              {profiles.map((pr) => {
                const on = selectedProfiles.includes(pr);
                return (
                  <button key={pr} onClick={() => toggleProfile(pr)} className={`px-2 py-0.5 rounded-md border font-mono ${on ? "border-accent text-accent bg-accent/10" : "border-border text-muted hover:text-text"}`}>{pr}</button>
                );
              })}
              <span className="text-muted/60">— applied on next Deploy</span>
            </div>
            {/* "Currently deployed with" reflects what's actually running (the
                server-persisted last-deploy profiles), which can lag the toggle
                chips above until Redeploy is clicked — that gap is the point of
                showing both. */}
            {deployed && (
              <div className="flex items-center gap-2 px-4 pb-2 flex-wrap text-muted">
                <span>Deployed with:</span>
                {deployedProfiles.length === 0 ? (
                  <span className="font-mono">none</span>
                ) : (
                  deployedProfiles.map((pr) => (
                    <span key={pr} className="font-mono bg-panel2 rounded px-1.5 py-0.5 text-text/80">{pr}</span>
                  ))
                )}
              </div>
            )}
          </div>
        )}

        <div className="flex-1 flex min-h-0">
          {/* File tree */}
          <div className="w-64 shrink-0 border-r border-border flex flex-col">
            <div className="flex items-center gap-1 p-2 border-b border-border">
              <span className="text-xs uppercase tracking-wide text-muted px-1">Files</span>
              <button className="btn-ghost px-1.5 py-1 ml-auto" title={`New file${currentDir ? ` in ${currentDir}/` : ""}`} onClick={addFile}><FilePlus className="h-4 w-4" /></button>
              <button className="btn-ghost px-1.5 py-1" title={`New folder${currentDir ? ` in ${currentDir}/` : ""}`} onClick={addDir}><FolderPlus className="h-4 w-4" /></button>
              <button className="btn-ghost px-1.5 py-1" title="Upload file" onClick={() => uploadRef.current?.click()}><Upload className="h-4 w-4" /></button>
              <input ref={uploadRef} type="file" className="hidden" onChange={(e) => e.target.files?.[0] && upload(e.target.files[0])} />
            </div>
            {currentDir && (
              <div className="flex items-center gap-1 px-2 py-1 border-b border-border text-[11px] text-accent font-mono" title={`New items are created in ${currentDir}/`}>
                <Folder className="h-3 w-3 shrink-0" />
                <span className="truncate">{currentDir}/</span>
                <button className="ml-auto text-muted hover:text-text" title="Create in the project root" onClick={() => setCurrentDir("")}><X className="h-3 w-3" /></button>
              </div>
            )}
            <div className="flex-1 overflow-auto p-1">
              {files === null ? <div className="p-3 text-muted text-sm flex items-center gap-2"><Spinner /> …</div> :
                files.length === 0 ? <div className="p-3 text-muted text-xs">No files</div> :
                buildTree(files).map((n) => (
                  <TreeItem key={n.path} node={n} depth={0} active={active} dirty={dirty} collapsed={collapsedDirs} currentDir={currentDir} onToggle={toggleDir} onSelect={select} onEnterDir={enterDir} onDelete={removeEntry} />
                ))}
            </div>
          </div>

          {/* Editor */}
          <div className="flex-1 flex flex-col min-w-0">
            <div className="flex items-center gap-2 p-2 border-b border-border">
              <span className="text-xs font-mono text-muted truncate">{active || "—"}</span>
              {liveVal !== "idle" && (
                <span className="text-[11px] flex items-center gap-1 shrink-0" title="Issues are underlined inline in the editor">
                  {liveVal === "checking" ? (
                    <><Loader2 className="h-3 w-3 animate-spin text-muted" /><span className="text-muted">checking…</span></>
                  ) : liveVal === "warning" ? (
                    <><AlertTriangle className="h-3 w-3 text-warn" /><span className="text-warn">warnings</span></>
                  ) : liveVal === "ok" ? (
                    <><CheckCircle2 className="h-3 w-3 text-ok" /><span className="text-ok">valid</span></>
                  ) : (
                    <><AlertCircle className="h-3 w-3 text-danger" /><span className="text-danger">invalid</span></>
                  )}
                </span>
              )}
              <div className="ml-auto flex items-center gap-1">
                {onComposeFile && (
                  <button className="btn-ghost px-2 py-1 text-xs disabled:opacity-40" disabled={!composeAvailable || busy === "resolve"} onClick={showResolved} title="Show the fully-resolved compose (anchors/interpolation/extends flattened)">
                    {busy === "resolve" ? <Loader2 className="h-3.5 w-3.5 animate-spin" /> : <Eye className="h-3.5 w-3.5" />} Resolved
                  </button>
                )}
                {onComposeFile && (
                  <button className="btn-ghost px-2 py-1 text-xs disabled:opacity-40" disabled={!composeAvailable || busy === "summary"} onClick={openSummary} title="Services / ports / volumes overview + port-conflict check">
                    {busy === "summary" ? <Loader2 className="h-3.5 w-3.5 animate-spin" /> : <Boxes className="h-3.5 w-3.5" />} Summary
                  </button>
                )}
                <button className="btn-ghost px-2 py-1 text-xs disabled:opacity-40" disabled={!active} title="Download this file" onClick={downloadActive}><Download className="h-3.5 w-3.5" /></button>
                <button className="btn-primary px-3 py-1 text-xs disabled:opacity-40" disabled={!dirty || busy === "save" || !active || activeFile?.binary} onClick={save}>
                  {busy === "save" ? <Loader2 className="h-3.5 w-3.5 animate-spin" /> : <Save className="h-3.5 w-3.5" />} Save
                </button>
              </div>
            </div>
            {activeFile?.tooLarge ? (
              <div className="p-4 text-sm text-muted">This file is too large to edit here.</div>
            ) : activeFile?.binary ? (
              <div className="p-4 flex flex-col items-start gap-3 text-sm text-muted">
                <div className="flex items-center gap-2"><FileBox className="h-4 w-4" /> Binary file ({fmtBytes(activeFile.size)}) — can't be edited as text.</div>
                <button className="btn-ghost px-3 py-1.5 text-xs" onClick={downloadActive}><Download className="h-3.5 w-3.5" /> Download</button>
              </div>
            ) : active ? (
              <div className="flex-1 min-h-0 overflow-hidden">
                <Suspense fallback={<div className="h-full grid place-items-center text-muted"><Spinner /></div>}>
                  <CodeEditor filename={active} value={draft} onChange={onEdit} serverCheck={serverCheck} />
                </Suspense>
              </div>
            ) : (
              <div className="flex-1 grid place-items-center text-sm text-muted">Select or add a file</div>
            )}
          </div>
        </div>
      </div>
      {summary && (
        <ComposeSummaryModal
          model={summary}
          stack={stack}
          lastDeployedProfiles={deployedProfiles}
          onClose={() => setSummary(null)}
        />
      )}
      {deployPreview && (
        <DeployPreviewModal
          preview={deployPreview}
          projectId={project.id}
          projectName={project.name}
          onClose={() => setDeployPreview(null)}
          onChanged={showPreview}
          onReconcile={async () => { await runCompose("deploy", { pull: true }); setDeployPreview(null); }}
          reconcileBusy={busy === "deploy"}
        />
      )}
      {showHistory && (
        <RevisionHistoryModal
          project={project}
          onClose={() => setShowHistory(false)}
          onOutput={onOutput}
          onRestored={(restoredProfiles) => {
            loadFiles();
            setDeployedProfiles(restoredProfiles);
            api.projectProfiles(project.id).then((r) => setProfiles(r.profiles)).catch(() => {});
          }}
        />
      )}
      {saveTpl && <SaveAsTemplateModal projectId={project.id} onClose={() => setSaveTpl(false)} onSaved={() => setSaveTpl(false)} />}
      {showSecrets && <ProjectSecretsModal project={project} onClose={() => setShowSecrets(false)} />}
    </div>
  );
}

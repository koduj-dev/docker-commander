import { createContext, useContext, useEffect, useRef, useState, type ReactNode } from "react";
import { useAuth } from "../auth/AuthContext";
import { AlertTriangle, X } from "lucide-react";

type ConfirmOpts = { title: string; message?: ReactNode; confirmLabel?: string; cancelLabel?: string; danger?: boolean };
type PromptOpts = { title: string; label?: string; defaultValue?: string; placeholder?: string; confirmLabel?: string };
type AlertOpts = { title: string; message?: ReactNode };

type Pending =
  | { kind: "confirm"; opts: ConfirmOpts; resolve: (v: boolean) => void }
  | { kind: "prompt"; opts: PromptOpts; resolve: (v: string | null) => void }
  | { kind: "alert"; opts: AlertOpts; resolve: () => void };

type DialogApi = {
  confirm: (o: ConfirmOpts) => Promise<boolean>;
  prompt: (o: PromptOpts) => Promise<string | null>;
  alert: (o: AlertOpts) => Promise<void>;
};

const Ctx = createContext<DialogApi | null>(null);

// useDialogs returns app-styled replacements for window.confirm/prompt/alert.
export function useDialogs(): DialogApi {
  const c = useContext(Ctx);
  if (!c) throw new Error("useDialogs must be used within <DialogProvider>");
  return c;
}

export function DialogProvider({ children }: { children: ReactNode }) {
  const [pending, setPendingState] = useState<Pending | null>(null);
  const [value, setValue] = useState("");
  // The open dialog, read synchronously: opening a second dialog while one is
  // up must settle the first, or its caller's await never returns (#400).
  const current = useRef<Pending | null>(null);

  const dismiss = (p: Pending) => {
    if (p.kind === "confirm") p.resolve(false);
    else if (p.kind === "prompt") p.resolve(null);
    else p.resolve();
  };

  // open shows next, settling any dialog it replaces as dismissed.
  const open = (next: Pending) => {
    if (signedOut.current) {
      dismiss(next);
      return;
    }
    const prev = current.current;
    current.current = next;
    if (prev) dismiss(prev);
    setPendingState(next);
  };

  // A dialog left open when the session ends (or on sign-out) would sit over
  // the sign-in screen, acting on a session that is gone (#394): dismiss it.
  // Tolerates a missing AuthProvider (tests render dialogs on their own): with
  // no provider there is no session to lose, and dialogs behave as before.
  const auth = useAuth();
  const user = auth?.user ?? null;
  // Read synchronously by open(): a request refused with 401 signs the tab out
  // before its caller's catch opens an error dialog, and by then the dismiss
  // effect below has already run — so a dialog opened with no user is settled
  // as dismissed at once instead of appearing over the sign-in screen.
  const signedOut = useRef(false);
  signedOut.current = auth != null && !user;
  useEffect(() => {
    if (user) return;
    const p = current.current;
    if (!p) return;
    current.current = null;
    setPendingState(null);
    dismiss(p);
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [user]);

  const api: DialogApi = {
    confirm: (opts) => new Promise((resolve) => open({ kind: "confirm", opts, resolve })),
    prompt: (opts) => new Promise((resolve) => { setValue(opts.defaultValue ?? ""); open({ kind: "prompt", opts, resolve }); }),
    alert: (opts) => new Promise((resolve) => open({ kind: "alert", opts, resolve })),
  };

  // settle clears the dialog and resolves the original promise. `accept` is the
  // confirm/submit action; otherwise it's a cancel/dismiss.
  const settle = (accept: boolean) => {
    const p = current.current;
    current.current = null;
    setPendingState(null);
    if (!p) return;
    if (p.kind === "confirm") p.resolve(accept);
    else if (p.kind === "prompt") p.resolve(accept ? value.trim() || null : null);
    else p.resolve();
  };

  return (
    <Ctx.Provider value={api}>
      {children}
      {pending && (
        <div className="fixed inset-0 z-[80] bg-black/60 grid place-items-center p-6" onClick={(e) => { e.stopPropagation(); settle(false); }}>
          <form
            className="card w-full max-w-xl flex flex-col"
            onClick={(e) => e.stopPropagation()}
            onSubmit={(e) => { e.preventDefault(); settle(true); }}
          >
            <div className="flex items-center gap-3 p-4 border-b border-border">
              {pending.kind === "confirm" && pending.opts.danger && <AlertTriangle className="h-4 w-4 text-danger shrink-0" />}
              <div className="font-medium">{pending.opts.title}</div>
              <button type="button" className="btn-ghost px-2 py-1.5 ml-auto" onClick={() => settle(false)}><X className="h-4 w-4" /></button>
            </div>

            {(pending.kind === "prompt" || !!pending.opts.message) && (
              <div className="p-4 space-y-3">
                {pending.kind !== "prompt" && pending.opts.message && <div className="text-sm text-muted whitespace-pre-line">{pending.opts.message}</div>}
                {pending.kind === "prompt" && (
                  <label className="block">
                    {pending.opts.label && <span className="label">{pending.opts.label}</span>}
                    <input autoFocus className="input" value={value} placeholder={pending.opts.placeholder} onChange={(e) => setValue(e.target.value)} />
                  </label>
                )}
              </div>
            )}

            <div className="flex justify-end gap-2 p-4 border-t border-border">
              {pending.kind !== "alert" && (
                <button type="button" className="btn-ghost px-3 py-1.5 text-sm" onClick={() => settle(false)}>
                  {pending.kind === "confirm" ? pending.opts.cancelLabel ?? "Cancel" : "Cancel"}
                </button>
              )}
              <button type="submit" className={`px-3 py-1.5 text-sm ${pending.kind === "confirm" && pending.opts.danger ? "btn-danger" : "btn-primary"}`}>
                {pending.kind === "alert" ? "OK" : pending.kind === "prompt" ? pending.opts.confirmLabel ?? "Save" : pending.opts.confirmLabel ?? "Confirm"}
              </button>
            </div>
          </form>
        </div>
      )}
    </Ctx.Provider>
  );
}

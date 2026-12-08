import { Info } from "lucide-react";
import { useCanWriteAllHosts } from "../auth/access";
import { sectionLabel } from "../lib/sections";

// Records with no host apply to every host (alert rules, log parse rules,
// project templates, service blocks, compose fragments, registries, adding a
// host), so the server takes changes to them only from an account that can write
// the section on every host. A host-scoped writer — change on staging, view on
// production — used to be offered the "New …" button and then refused.
//
// useInstanceWideBlocked is true only once access is KNOWN to fall short: while
// it loads, or if loading fails, the controls stay as they were and the server
// stays the gate.
export function useInstanceWideBlocked(section: string): boolean {
  return useCanWriteAllHosts(section) === false;
}

export function instanceWideReason(section: string): string {
  return `Changes here apply to every host, so they need write access to "${sectionLabel(section)}" on every host.`;
}

export function InstanceWideNotice({ section }: { section: string }) {
  return (
    <div role="note" className="card p-3 text-sm text-muted flex items-start gap-2">
      <Info className="h-4 w-4 text-accent shrink-0 mt-0.5" />
      <span>{instanceWideReason(section)} You can view them; ask an admin if you need to change them.</span>
    </div>
  );
}

// gated is the props of a control that changes an instance-wide record: the
// same button, disabled with the reason as its tooltip when access is known to
// fall short. Disabled rather than hidden, so the page looks the same for
// everyone and says why a control can't be used.
export function gated(blocked: boolean, section: string, title?: string): { disabled: boolean; title?: string; "aria-disabled"?: boolean } {
  return blocked ? { disabled: true, title: instanceWideReason(section), "aria-disabled": true } : { disabled: false, title };
}

/** @vitest-environment happy-dom */
import { describe, it, expect, beforeEach, afterEach, vi } from "vitest";
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { BuildModal } from "./BuildModal";
import { setUnauthorizedHandler } from "../lib/unauthorized";

// The build streams its output, so it calls fetch itself rather than through
// api.ts. A lost session (401) must still send the app to sign-in (#394), and
// a refusal must show the server's reason.

let container: HTMLDivElement;
let root: Root;
const originalFetch = globalThis.fetch;

beforeEach(async () => {
  (globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
  container = document.createElement("div");
  document.body.appendChild(container);
  root = createRoot(container);
  await act(async () => root.render(<BuildModal onClose={() => {}} onDone={() => {}} />));
});
afterEach(() => {
  act(() => root.unmount());
  container.remove();
  globalThis.fetch = originalFetch;
  setUnauthorizedHandler(null);
});

async function submitWith(status: number, body: string) {
  globalThis.fetch = vi.fn().mockResolvedValue({ ok: status < 400, status, statusText: "Unauthorized", body: null, text: () => Promise.resolve(body) }) as unknown as typeof fetch;
  const input = container.querySelector('input[type="file"]') as HTMLInputElement;
  const f = new File(["x"], "ctx.tar");
  Object.defineProperty(input, "files", { value: [f] });
  await act(async () => input.dispatchEvent(new Event("change", { bubbles: true })));
  await act(async () => (container.querySelector("form") as HTMLFormElement).requestSubmit());
}

describe("BuildModal and a lost session", () => {
  it("reports the 401 so the app signs out", async () => {
    const h = vi.fn();
    setUnauthorizedHandler(h);
    await submitWith(401, "unauthorized");
    expect(h).toHaveBeenCalledTimes(1);
  });

  it("shows the server's reason for a refused build", async () => {
    await submitWith(403, JSON.stringify({ error: "read-only" }));
    expect(container.textContent).toContain("read-only");
  });
});

/** @vitest-environment happy-dom */
import { describe, it, expect, beforeEach, afterEach, vi } from "vitest";
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { DialogProvider, useDialogs } from "./Dialog";

// #394: a confirm left open when the session ends would sit over the sign-in
// screen. It is dismissed (resolving as cancelled) once there is no user.

const auth = vi.hoisted(() => ({ user: { id: 1, username: "a" } as object | null }));
vi.mock("../auth/AuthContext", () => ({ useAuth: () => ({ user: auth.user }) }));

let container: HTMLDivElement;
let root: Root;
let dialogs: ReturnType<typeof useDialogs>;
function Grab() { dialogs = useDialogs(); return null; }
const render = () => act(async () => root.render(<DialogProvider><Grab /></DialogProvider>));

beforeEach(async () => {
  (globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
  auth.user = { id: 1, username: "a" };
  container = document.createElement("div");
  document.body.appendChild(container);
  root = createRoot(container);
  await render();
});
afterEach(() => { act(() => root.unmount()); container.remove(); });

describe("dialogs and the session", () => {
  it("dismisses an open dialog when the user is signed out", async () => {
    let answer: boolean | undefined;
    await act(async () => { void dialogs.confirm({ title: "Delete it?" }).then((v) => { answer = v; }); });
    expect(container.textContent).toContain("Delete it?");
    auth.user = null;
    await render();
    expect(container.textContent).not.toContain("Delete it?");
    expect(answer).toBe(false);
  });

  it("leaves a dialog alone while the user stays signed in", async () => {
    await act(async () => { void dialogs.confirm({ title: "Delete it?" }); });
    auth.user = { id: 1, username: "a" };
    await render();
    expect(container.textContent).toContain("Delete it?");
  });
});

// A 401 signs the tab out BEFORE the failed call's catch opens its error
// dialog: a dialog opened with no user must not appear over the sign-in screen.
describe("a dialog opened after sign-out", () => {
  it("is settled as dismissed and never shown", async () => {
    auth.user = null;
    await render();
    let answer: boolean | undefined;
    let alerted = false;
    await act(async () => {
      void dialogs.confirm({ title: "Late confirm" }).then((v) => { answer = v; });
      void dialogs.alert({ title: "Late error" }).then(() => { alerted = true; });
    });
    expect(container.textContent).not.toContain("Late confirm");
    expect(container.textContent).not.toContain("Late error");
    expect(answer).toBe(false);
    expect(alerted).toBe(true);
  });

  it("opens normally again once signed in", async () => {
    auth.user = { id: 2, username: "b" };
    await render();
    await act(async () => { void dialogs.confirm({ title: "Fresh confirm" }); });
    expect(container.textContent).toContain("Fresh confirm");
  });
});

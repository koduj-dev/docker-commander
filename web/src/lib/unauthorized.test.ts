import { describe, it, expect, vi, afterEach } from "vitest";
import { noteResponse, requestStarted, sessionEndingStatus, setUnauthorizedHandler } from "./unauthorized";
import { api } from "./api";

// #394: a session ended under an open tab must send the app back to the sign-in
// screen, while a wrong password on the sign-in screen must not.

afterEach(() => setUnauthorizedHandler(null));

describe("sessionEndingStatus", () => {
  it("is a 401 from any signed-in API route", () => {
    expect(sessionEndingStatus("/api/containers?host=2", 401)).toBe(true);
    expect(sessionEndingStatus("/api/auth/me", 401)).toBe(true);
    expect(sessionEndingStatus("/api/auth/me/access", 401)).toBe(true);
    expect(sessionEndingStatus("/api/auth/sessions", 401)).toBe(true);
  });

  it("is never another status", () => {
    expect(sessionEndingStatus("/api/containers", 403)).toBe(false);
    expect(sessionEndingStatus("/api/containers", 500)).toBe(false);
  });

  it("ignores the public sign-in routes, whose 401 means wrong credentials", () => {
    for (const p of ["/api/auth/login", "/api/auth/2fa", "/api/auth/2fa/webauthn/finish", "/api/auth/passkey/finish", "/api/auth/status", "/api/auth/logout", "/api/auth/setup"]) {
      expect(sessionEndingStatus(p, 401), p).toBe(false);
    }
  });

  it("matches a public route by segment, not by prefix", () => {
    // "/api/auth/loginx" is not the login route.
    expect(sessionEndingStatus("/api/auth/loginx", 401)).toBe(true);
    expect(sessionEndingStatus("/api/auth/2faq", 401)).toBe(true);
  });
});

describe("noteResponse", () => {
  it("calls the handler for a session-ending response only", () => {
    const h = vi.fn();
    setUnauthorizedHandler(h);
    noteResponse("/api/auth/login", 401);
    noteResponse("/api/containers", 200);
    expect(h).not.toHaveBeenCalled();
    noteResponse("/api/containers", 401);
    expect(h).toHaveBeenCalledTimes(1);
  });
});

describe("the API client", () => {
  const originalFetch = globalThis.fetch;
  afterEach(() => { globalThis.fetch = originalFetch; });

  it("reports every response, so a 401 from any call reaches the handler", async () => {
    const h = vi.fn();
    setUnauthorizedHandler(h);
    globalThis.fetch = vi.fn().mockResolvedValue({ ok: false, status: 401, statusText: "Unauthorized", text: () => Promise.resolve("unauthorized") }) as unknown as typeof fetch;
    await expect(api.containers()).rejects.toMatchObject({ status: 401 });
    expect(h).toHaveBeenCalledTimes(1);
  });
});

// Changing the password moves this tab onto a new session token and ends the
// old one. A poll sent with the old cookie just before that answer comes back
// 401 — and must not sign out a tab that is still signed in.
describe("a session replaced by this tab", () => {
  it("ignores a 401 for a request sent before the password change answered", () => {
    const h = vi.fn();
    setUnauthorizedHandler(h);
    const poll = requestStarted();
    noteResponse("/api/auth/me/password", 200, requestStarted());
    noteResponse("/api/containers", 401, poll);
    expect(h).not.toHaveBeenCalled();
    // A request sent after it is judged normally.
    noteResponse("/api/containers", 401, requestStarted());
    expect(h).toHaveBeenCalledTimes(1);
  });

  it("a refused password change replaces nothing", () => {
    const h = vi.fn();
    setUnauthorizedHandler(h);
    const poll = requestStarted();
    noteResponse("/api/auth/me/password", 400, requestStarted());
    noteResponse("/api/containers", 401, poll);
    expect(h).toHaveBeenCalledTimes(1);
  });
});

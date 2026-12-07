/** @vitest-environment happy-dom */
import { describe, it, expect, beforeEach, afterEach, vi } from "vitest";

// #394: when the session ends the live socket must stop reconnecting (every
// attempt is refused without a session), and open again after the next sign-in.

class FakeSocket {
  static OPEN = 1;
  static all: FakeSocket[] = [];
  readyState = 0;
  onopen: (() => void) | null = null;
  onmessage: (() => void) | null = null;
  onclose: (() => void) | null = null;
  onerror: (() => void) | null = null;
  constructor() { FakeSocket.all.push(this); }
  send() {}
  close() { this.readyState = 3; this.onclose?.(); }
}

beforeEach(() => {
  FakeSocket.all = [];
  vi.stubGlobal("WebSocket", FakeSocket);
  vi.useFakeTimers();
  vi.resetModules();
});
afterEach(() => { vi.useRealTimers(); vi.unstubAllGlobals(); });

describe("stopLive / ensureLive", () => {
  it("stops the reconnect loop", async () => {
    const { ensureLive, stopLive } = await import("./live");
    ensureLive();
    expect(FakeSocket.all.length).toBe(1);
    stopLive();
    expect(FakeSocket.all[0].readyState).toBe(3); // closed by us
    FakeSocket.all[0].onclose?.(); // a late close event from the server side
    vi.advanceTimersByTime(10_000);
    expect(FakeSocket.all.length).toBe(1); // no reconnect attempts
  });

  it("opens the socket again on the next ensureLive", async () => {
    const { ensureLive, stopLive } = await import("./live");
    ensureLive();
    stopLive();
    ensureLive();
    expect(FakeSocket.all.length).toBe(2);
  });

  it("reconnects as before while the session lives", async () => {
    const { ensureLive } = await import("./live");
    ensureLive();
    FakeSocket.all[0].close();
    vi.advanceTimersByTime(1500);
    expect(FakeSocket.all.length).toBe(2);
  });
});

// A real socket reports its close asynchronously. stopLive then a quick
// ensureLive (sign out, sign straight back in) used to let the OLD socket's
// late close schedule a reconnect, leaving two sockets.
class AsyncCloseSocket extends FakeSocket {
  close() {
    this.readyState = 3;
    setTimeout(() => this.onclose?.(), 0);
  }
}

describe("a late close from a stopped socket", () => {
  it("does not open a second socket next to the new one", async () => {
    vi.stubGlobal("WebSocket", AsyncCloseSocket);
    const { ensureLive, stopLive } = await import("./live");
    ensureLive();
    stopLive();
    ensureLive();
    expect(FakeSocket.all.length).toBe(2);
    vi.advanceTimersByTime(10_000);
    expect(FakeSocket.all.length).toBe(2);
  });
});

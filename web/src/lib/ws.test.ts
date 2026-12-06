/** @vitest-environment happy-dom */
import { describe, it, expect, beforeEach, afterEach, vi } from "vitest";
import { LiveSocket } from "./ws";

// #393: after a reconnect the log tail was appended a second time, and a
// subscribe made while the socket was down went out twice (queued + re-sent).

class FakeSocket {
  static OPEN = 1;
  static all: FakeSocket[] = [];
  readyState = 0;
  sent: Record<string, unknown>[] = [];
  onopen: (() => void) | null = null;
  onmessage: ((ev: { data: string }) => void) | null = null;
  onclose: (() => void) | null = null;
  onerror: (() => void) | null = null;
  constructor(public url: string) {
    FakeSocket.all.push(this);
  }
  send(msg: string) {
    this.sent.push(JSON.parse(msg));
  }
  open() {
    this.readyState = FakeSocket.OPEN;
    this.onopen?.();
  }
  drop() {
    this.readyState = 3;
    this.onclose?.();
  }
  close() {
    this.drop();
  }
}

const subscribes = (s: FakeSocket) => s.sent.filter((m) => m.type === "subscribe").map((m) => m.subId);

beforeEach(() => {
  FakeSocket.all = [];
  vi.stubGlobal("WebSocket", FakeSocket);
  vi.useFakeTimers();
});
afterEach(() => {
  vi.useRealTimers();
  vi.unstubAllGlobals();
});

describe("LiveSocket", () => {
  it("sends a subscribe made before the socket opened exactly once", () => {
    const live = new LiveSocket();
    live.connect();
    live.subscribeLogs("logs:a", "a", "300", () => {});
    FakeSocket.all[0].open();
    expect(subscribes(FakeSocket.all[0])).toEqual(["logs:a"]);
  });

  it("sends a subscribe made while reconnecting exactly once", () => {
    const live = new LiveSocket();
    live.connect();
    FakeSocket.all[0].open();
    FakeSocket.all[0].drop();
    live.subscribeLogs("logs:b", "b", "300", () => {});
    vi.advanceTimersByTime(1500);
    FakeSocket.all[1].open();
    expect(subscribes(FakeSocket.all[1])).toEqual(["logs:b"]);
  });

  it("on reconnect tells each subscriber to reset BEFORE its tail is requested again", () => {
    const live = new LiveSocket();
    const events: string[] = [];
    live.connect();
    live.subscribeLogs("logs:a", "a", "300", (f) => events.push(f.type));
    FakeSocket.all[0].open();
    FakeSocket.all[0].onmessage?.({ data: JSON.stringify({ type: "log", subId: "logs:a", data: {} }) });
    expect(events).toEqual(["log"]);

    FakeSocket.all[0].drop();
    vi.advanceTimersByTime(1500);
    const next = FakeSocket.all[1];
    const origSend = next.send.bind(next);
    next.send = (msg: string) => { events.push("sent"); origSend(msg); };
    next.open();

    expect(events).toEqual(["log", "reset", "sent"]);
    expect(subscribes(next)).toEqual(["logs:a"]);
  });

  it("the first open is not a reset", () => {
    const live = new LiveSocket();
    const events: string[] = [];
    live.subscribeLogs("logs:a", "a", "300", (f) => events.push(f.type));
    live.connect();
    FakeSocket.all[0].open();
    expect(events).toEqual([]);
  });

  it("does not re-subscribe what was unsubscribed while disconnected", () => {
    const live = new LiveSocket();
    live.connect();
    live.subscribeLogs("logs:a", "a", "300", () => {});
    FakeSocket.all[0].open();
    FakeSocket.all[0].drop();
    live.unsubscribe("logs:a");
    vi.advanceTimersByTime(1500);
    FakeSocket.all[1].open();
    expect(FakeSocket.all[1].sent).toEqual([]);
  });
});

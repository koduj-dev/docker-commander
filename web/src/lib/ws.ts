// Multiplexed WebSocket client matching the Go hub protocol. One socket carries
// many subscriptions (stats/logs), each identified by a caller-chosen subId.

import { hostIdOrZero } from "./host";
import { wsUrl } from "./base";

type Frame =
  | { type: "stats"; subId: string; data: unknown }
  | { type: "log"; subId: string; data: unknown }
  | { type: "error"; subId: string; message: string }
  | { type: "end"; subId: string }
  | { type: "pong"; subId: string }
  // Synthetic, never from the server: the socket reconnected and this
  // subscription is being sent again. A logs subscription re-sends its tail, so
  // the consumer drops the lines it holds first or shows them twice (#393).
  | { type: "reset"; subId: string };

type Handler = (frame: Frame) => void;

export class LiveSocket {
  private ws: WebSocket | null = null;
  private handlers = new Map<string, Handler>();
  // The subscribe message of every live subscription. It is the only record of
  // what to subscribe: a message is never queued while the socket is down,
  // because onopen sends this whole map. Queuing as well used to send a
  // subscribe made while disconnected twice — once from the queue, once as a
  // re-subscription (#393).
  private subscriptions = new Map<string, object>();
  private reconnectTimer: number | null = null;
  private closedByUser = false;
  // Whether a socket has opened before: the first open subscribes, every later
  // one RE-subscribes and tells the consumers to reset.
  private opened = false;

  connect() {
    this.closedByUser = false;
    const ws = new WebSocket(wsUrl("/api/ws"));
    this.ws = ws;

    // The `this.ws !== ws` checks in onopen/onmessage/onerror are defence in
    // depth: close() detaches a socket's handlers, so they can't run for one
    // the client has let go of.
    ws.onopen = () => {
      if (this.ws !== ws) return;
      const reconnect = this.opened;
      this.opened = true;
      for (const [subId, msg] of this.subscriptions) {
        if (reconnect) this.handlers.get(subId)?.({ type: "reset", subId });
        ws.send(JSON.stringify(msg));
      }
    };
    ws.onmessage = (ev) => {
      if (this.ws !== ws) return;
      const frame = JSON.parse(ev.data) as Frame;
      this.handlers.get(frame.subId)?.(frame);
    };
    // Only the CURRENT socket's close reconnects. A socket closed by close()
    // can report its close after connect() has opened its successor (and reset
    // closedByUser); acting on it then would schedule a second socket and
    // orphan the first.
    ws.onclose = () => {
      if (this.ws !== ws) return;
      this.ws = null;
      if (!this.closedByUser) this.scheduleReconnect();
    };
    ws.onerror = () => {
      if (this.ws === ws) ws.close();
    };
  }

  private scheduleReconnect() {
    if (this.reconnectTimer != null) return;
    this.reconnectTimer = window.setTimeout(() => {
      this.reconnectTimer = null;
      // onopen subscribes everything still in the map.
      this.connect();
    }, 1500);
  }

  // sendNow sends when the socket is open and otherwise drops the message:
  // subscribe state lives in `subscriptions`, and an unsubscribe for a socket
  // that is gone has nothing to undo.
  private sendNow(obj: object) {
    if (this.ws && this.ws.readyState === WebSocket.OPEN) this.ws.send(JSON.stringify(obj));
  }

  private subscribe(subId: string, msg: object, onFrame: Handler) {
    this.handlers.set(subId, onFrame);
    this.subscriptions.set(subId, msg);
    this.sendNow(msg);
  }

  subscribeStats(subId: string, containerId: string, onFrame: Handler) {
    this.subscribe(subId, { type: "subscribe", channel: "stats", subId, containerId, hostId: hostIdOrZero() }, onFrame);
  }

  subscribeLogs(subId: string, containerId: string, tail: string, onFrame: Handler) {
    this.subscribe(subId, { type: "subscribe", channel: "logs", subId, containerId, tail, hostId: hostIdOrZero() }, onFrame);
  }

  unsubscribe(subId: string) {
    this.handlers.delete(subId);
    this.subscriptions.delete(subId);
    this.sendNow({ type: "unsubscribe", subId });
  }

  close() {
    this.closedByUser = true;
    if (this.reconnectTimer != null) window.clearTimeout(this.reconnectTimer);
    this.reconnectTimer = null;
    const old = this.ws;
    this.ws = null;
    if (old) {
      // Detached first: whatever it reports from now on is about a socket the
      // client no longer owns.
      old.onopen = old.onmessage = old.onclose = old.onerror = null;
      old.close();
    }
    this.handlers.clear();
    this.subscriptions.clear();
  }
}

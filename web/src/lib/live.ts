import { LiveSocket } from "./ws";

// A single shared WebSocket for the whole app. Components subscribe/unsubscribe
// by a unique subId; the socket reconnects automatically.
export const live = new LiveSocket();

let started = false;

// ensureLive opens the socket on first use, and again after stopLive.
export function ensureLive() {
  if (!started) {
    started = true;
    live.connect();
  }
}

// stopLive closes the socket and ends its reconnect loop, when the session ends
// or the user signs out (#394): without a session every reconnect is refused,
// and the loop retried every 1.5 s for as long as the sign-in screen was open.
// The next page that needs it after signing in opens it again (ensureLive).
export function stopLive() {
  if (!started) return;
  started = false;
  live.close();
}

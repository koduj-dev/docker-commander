// What the app does when the server says the session is gone (#394).
//
// A session can end under an open tab: it expires, it is revoked from another
// device ("Sign out everywhere else"), or the password changes. Before this, the
// tab carried on: every poll failed with 401, the pages turned the failures into
// empty state ("No containers found"), and every action failed silently. The
// right answer is the sign-in screen, once.
//
// It lives apart from api.ts so AuthContext can register a handler without
// pulling in the whole client (and so tests that mock the client keep working).

// The public auth routes answer 401 for wrong credentials or an expired login
// challenge, not for a lost session: the sign-in screen handles those itself.
const PUBLIC_AUTH = [
  "/api/auth/status",
  "/api/auth/setup",
  "/api/auth/login",
  "/api/auth/2fa",
  "/api/auth/passkey/",
  "/api/auth/webauthn/support",
  // Already leaving: a 401 here must not start a second sign-out.
  "/api/auth/logout",
];

// sessionEndingStatus says whether a response to path means the session ended.
export function sessionEndingStatus(path: string, status: number): boolean {
  if (status !== 401) return false;
  const p = path.split("?")[0];
  return !PUBLIC_AUTH.some((pre) => p === pre || (pre.endsWith("/") ? p.startsWith(pre) : p.startsWith(pre + "/")));
}

// Responses that replace the session cookie: signing in, and changing the
// password, which moves this tab's session onto a new token and ends the old
// one. A request sent with the old cookie just before that answer can come back
// 401 although this tab is still signed in, so a 401 counts only for a request
// that started after the newest replacement.
const ROTATES = ["/api/auth/me/password", "/api/auth/login", "/api/auth/2fa", "/api/auth/passkey/finish", "/api/auth/setup"];
let generation = 0;

// requestStarted is called as a request goes out; pass its result to
// noteResponse with the answer.
export function requestStarted(): number {
  return generation;
}

let handler: (() => void) | null = null;

// setUnauthorizedHandler registers what to do on a lost session (AuthContext);
// null unregisters it.
export function setUnauthorizedHandler(fn: (() => void) | null): void {
  handler = fn;
}

// noteResponse is called with every API response, and the generation the
// request started in (requestStarted).
export function noteResponse(path: string, status: number, startedIn: number = generation): void {
  const p = path.split("?")[0];
  if (status >= 200 && status < 300 && ROTATES.some((r) => p === r || p.startsWith(r + "/"))) {
    generation++;
    return;
  }
  if (startedIn < generation) return; // sent with a cookie since replaced
  if (sessionEndingStatus(path, status)) handler?.();
}

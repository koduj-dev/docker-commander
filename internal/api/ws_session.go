package api

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/coder/websocket"

	"github.com/koduj-dev/docker-commander/internal/auth"
)

// wsSessionRecheck is how often an open WebSocket re-checks that its session is
// still live. A var so tests can shorten it.
var wsSessionRecheck = 30 * time.Second

// wsSessionCheckTimeout bounds one session check. Without it a query stuck on
// a busy database waited on the socket's own context, so the watchdog never
// reached its next tick, error count or expiry check. A var for tests.
var wsSessionCheckTimeout = 5 * time.Second

// wsSessionMaxErrors is how many consecutive "the store couldn't answer" checks
// an open socket rides out before it is closed anyway (fail closed, eventually).
const wsSessionMaxErrors = 3

// acceptWS is the only way a WebSocket is accepted in this package (pinned by
// TestEveryWebSocketGoesThroughAcceptWS). It upgrades the connection and ties
// it to the caller's session: a socket outlives the request that opened it,
// and "signing out, revoking a session or changing the password applies on the
// next request" has to hold for an open exec shell, an event stream or a pull
// just as much (GHSA-vxg7-3xw7-pw53).
//
// The returned context is cancelled — and the socket closed with
// StatusPolicyViolation — once the session is over: expired, revoked, epoch
// bumped or the account gone. A run of transient store errors is ridden out up
// to wsSessionMaxErrors, so one busy-database moment doesn't cut every open
// shell. Callers derive their own contexts from it and must call stop.
func (s *Server) acceptWS(w http.ResponseWriter, r *http.Request, opts *websocket.AcceptOptions) (conn *websocket.Conn, ctx context.Context, stop func(), err error) {
	claims, ok := auth.ClaimsFrom(r.Context())
	if !ok {
		writeErr(w, http.StatusUnauthorized, "unauthorized")
		return nil, nil, nil, errors.New("unauthorized")
	}
	conn, err = websocket.Accept(w, r, opts)
	if err != nil {
		return nil, nil, nil, err
	}
	ctx, cancel := context.WithCancel(r.Context())
	end := func(reason string) {
		_ = conn.Close(websocket.StatusPolicyViolation, reason)
		cancel()
	}
	// The token's own expiry ends the socket on a timer of its own, not only
	// in the check loop below: a store call that ignores its deadline can hold
	// the loop, but not this.
	expiry := func() bool { return true }
	if claims.ExpiresAt != nil {
		t := time.AfterFunc(time.Until(claims.ExpiresAt.Time), func() { end("session ended") })
		expiry = t.Stop
	}
	stop = func() {
		expiry()
		cancel()
	}
	go func() {
		t := time.NewTicker(wsSessionRecheck)
		defer t.Stop()
		failures := 0
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
			checkCtx, checkDone := context.WithTimeout(ctx, wsSessionCheckTimeout)
			alive, err := s.mw.SessionState(checkCtx, claims)
			checkDone()
			switch {
			case err != nil && ctx.Err() == nil:
				failures++
				if failures < wsSessionMaxErrors {
					continue
				}
				end("session could not be verified")
			case err != nil:
				return // shutting down anyway
			case alive:
				failures = 0
				continue
			default:
				end("session ended")
			}
			return
		}
	}()
	return conn, ctx, stop, nil
}

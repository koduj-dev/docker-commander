package api

import (
	"net/http"

	"github.com/coder/websocket"

	"github.com/koduj-dev/docker-commander/internal/auth"
)

// handleWebSocket upgrades the connection and hands it to the hub. The request
// has already passed RequireSession middleware (cookie or ?token=), so an
// authenticated session is guaranteed here. The hub stream is itself RBAC-gated:
// each subscription's channel maps to a section, checked against the user's live
// permissions, so a user can only stream stats/logs for sections they may see.
func (s *Server) handleWebSocket(w http.ResponseWriter, r *http.Request) {
	claims, ok := auth.ClaimsFrom(r.Context())
	if !ok {
		writeErr(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	if _, err := s.store.UserByID(r.Context(), claims.UserID); err != nil {
		writeErr(w, http.StatusUnauthorized, "unauthorized")
		return
	}

	opts := &websocket.AcceptOptions{}
	if s.cfg.Dev {
		// In dev the frontend runs on a different origin (Vite); allow it.
		opts.InsecureSkipVerify = true
	}
	conn, ctx, stop, err := s.acceptWS(w, r, opts)
	if err != nil {
		return
	}
	defer stop()
	// Stream frames are gated per channel AND per host against the user's live
	// RBAC. An unrecognised channel is denied outright (fail closed). The host
	// comes from the subscribe frame: the WebSocket is the one surface where a
	// host is named outside the URL, so it has to be checked here rather than in
	// the permissions middleware.
	//
	// The session and the account are re-read on every subscribe, not taken from
	// the upgrade: a socket outlives the request that opened it, and "logout,
	// revoke or a password change applies on the next request" has to hold for
	// the next subscribe frame too (GHSA-vxg7-3xw7-pw53). Subscribes are rare
	// (page navigation), so the extra indexed reads are cheap.
	allow := func(channel string, hostID int64) bool {
		section, ok := wsChannelSection(channel)
		if !ok {
			return false
		}
		if !s.mw.SessionLive(ctx, claims) {
			return false
		}
		cur, err := s.store.UserByID(ctx, claims.UserID)
		if err != nil {
			return false
		}
		return s.checkAccess(ctx, cur, section, false, hostID) == nil
	}
	// Streams already running end with the session too: acceptWS closes the
	// socket and cancels ctx once it is over.
	// Serve blocks until the client disconnects.
	s.hub.Serve(ctx, conn, allow)
	_ = conn.CloseNow()
}

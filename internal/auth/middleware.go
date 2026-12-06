package auth

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/koduj-dev/docker-commander/internal/store"
)

// SessionCookie is the name of the httpOnly cookie carrying the session JWT.
const SessionCookie = "dc_session"

type ctxKey int

const claimsKey ctxKey = 0

// Middleware enforces a valid, fully-authenticated session token. It reads the
// token from the session cookie first, then falls back to an Authorization
// Bearer header (useful for API clients and tooling).
type Middleware struct {
	tokens *TokenManager
	// epochs answers "is this account's session generation still the one this
	// token was minted with". Nil disables the check, which only the narrowest
	// unit tests do — production always wires the store.
	epochs SessionEpochSource
}

// SessionEpochSource reports an account's current session generation, and
// ErrNotFound (or any error) if the account is gone. It also answers whether a
// particular session is still recorded, which is what makes revoking one from
// the profile take effect against a self-contained token.
type SessionEpochSource interface {
	SessionEpoch(ctx context.Context, userID int64) (int64, error)
	SessionExists(ctx context.Context, id string, userID int64) (bool, error)
	TouchSession(ctx context.Context, id string) error
}

// NewMiddleware builds auth middleware backed by the given token manager and the
// source of session generations.
func NewMiddleware(tokens *TokenManager, epochs SessionEpochSource) *Middleware {
	return &Middleware{tokens: tokens, epochs: epochs}
}

// RequireSession wraps next, rejecting requests without a valid session token.
func (m *Middleware) RequireSession(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		claims, err := m.extract(r)
		// The id is required, not merely present in practice. A JWT's jti is
		// optional, so a signed token without one parses cleanly and arrives here
		// with ID == "" — and everything downstream keys on it: the session row that
		// makes revocation work, and the step-up rate-limit bucket, which would
		// collapse from per-session back to per-account and hand a stolen session
		// the power to lock its owner out of recovery. Refusing it makes both
		// structural rather than incidental.
		if err != nil || claims.Kind != KindSession || claims.ID == "" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		// A JWT is self-contained, so a password change (or a deleted account)
		// reaches nothing that is already out there. Comparing the token's epoch
		// with the account's current one is what makes those take effect now
		// rather than whenever the token happens to expire.
		//
		// It costs one indexed read per request. The alternative — trusting the
		// token until its TTL runs out — is what lets a stolen session survive the
		// reset performed precisely to end it.
		if m.epochs != nil {
			if !m.SessionLive(r.Context(), claims) {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			// Best-effort: the store writes only when the value is a minute stale,
			// and a failure here must not cost the user their request.
			_ = m.epochs.TouchSession(r.Context(), claims.ID)
		}
		ctx := context.WithValue(r.Context(), claimsKey, claims)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// SessionLive reports whether a parsed session token is still a live session:
// the account's session epoch matches the token's, and the session row still
// exists. A JWT is self-contained, so these two reads are the only thing that
// makes a password change (or a deleted account) and a revocation take effect
// now rather than whenever the token happens to expire.
//
// The epoch check costs one indexed read. The alternative — trusting the token
// until its TTL runs out — is what lets a stolen session survive the reset
// performed precisely to end it. And the session itself must still exist:
// revoking one from the profile deletes its row, which is what stops the token.
// A token minted before sessions were recorded has no row and is refused:
// everyone signs in once after the upgrade, which is the honest cost of being
// able to say what is signed in.
//
// Every place that accepts a session cookie outside RequireSession must ask
// this too. The OAuth consent page didn't, so a revoked session could still
// mint an MCP token (GHSA-vxg7-3xw7-pw53).
func (m *Middleware) SessionLive(ctx context.Context, claims *Claims) bool {
	alive, err := m.SessionState(ctx, claims)
	return alive && err == nil // a request fails closed on a store error
}

// SessionState is SessionLive with the two kinds of "no" told apart: alive is
// false with a nil error when the session is definitively over (expired,
// revoked, epoch bumped, account gone), and err is non-nil when the store could
// not answer. A request should refuse either way; a long-lived connection
// should end on the first and ride out a brief run of the second, rather than
// cut every open shell on one busy-database moment.
//
// It also checks the token's own expiry. A request's token was just parsed, so
// that is redundant there; a WebSocket keeps the claims it was opened with, and
// would otherwise outlive its JWT.
func (m *Middleware) SessionState(ctx context.Context, claims *Claims) (alive bool, err error) {
	if claims == nil || claims.Kind != KindSession || claims.ID == "" {
		return false, nil
	}
	if claims.ExpiresAt != nil && !time.Now().Before(claims.ExpiresAt.Time) {
		return false, nil
	}
	if m.epochs == nil {
		return true, nil // no store wired (unit tests of the token layer alone)
	}
	epoch, err := m.epochs.SessionEpoch(ctx, claims.UserID)
	if errors.Is(err, store.ErrNotFound) {
		return false, nil // the account was deleted
	}
	if err != nil {
		return false, err
	}
	if epoch != claims.Epoch {
		return false, nil
	}
	live, err := m.epochs.SessionExists(ctx, claims.ID, claims.UserID)
	if err != nil {
		return false, err
	}
	return live, nil
}

// extract pulls and validates the token from the request.
func (m *Middleware) extract(r *http.Request) (*Claims, error) {
	var raw string
	if c, err := r.Cookie(SessionCookie); err == nil {
		raw = c.Value
	} else if h := r.Header.Get("Authorization"); strings.HasPrefix(h, "Bearer ") {
		raw = strings.TrimPrefix(h, "Bearer ")
	} else if q := r.URL.Query().Get("token"); q != "" && isWebSocketUpgrade(r) {
		// Allowed only for WebSocket upgrades, where the browser's WebSocket API
		// cannot set an Authorization header. Every other route must use the
		// cookie or a Bearer header — a query token otherwise ends up in access
		// logs, browser history and proxies, which is a bearer credential leak.
		raw = q
	}
	if raw == "" {
		return nil, http.ErrNoCookie
	}
	return m.tokens.Parse(raw)
}

// isWebSocketUpgrade reports whether r is a WebSocket upgrade handshake, per
// RFC 6455: an Upgrade: websocket header and Connection containing "upgrade"
// among its (possibly comma-separated) tokens.
func isWebSocketUpgrade(r *http.Request) bool {
	if !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
		return false
	}
	for _, tok := range strings.Split(r.Header.Get("Connection"), ",") {
		if strings.EqualFold(strings.TrimSpace(tok), "upgrade") {
			return true
		}
	}
	return false
}

// ClaimsFrom returns the authenticated claims stored in the request context.
func ClaimsFrom(ctx context.Context) (*Claims, bool) {
	c, ok := ctx.Value(claimsKey).(*Claims)
	return c, ok
}

// WithClaims returns a context carrying the given claims, the counterpart to
// ClaimsFrom. RequireSession uses the same key after verifying a token; this is
// exposed for composing authenticated contexts (and tests).
func WithClaims(ctx context.Context, c *Claims) context.Context {
	return context.WithValue(ctx, claimsKey, c)
}

// ParseSessionToken validates a raw token and ensures it is a session token.
// Used by the WebSocket handler which authenticates before upgrading.
func (m *Middleware) ParseSessionToken(raw string) (*Claims, error) {
	c, err := m.tokens.Parse(raw)
	if err != nil {
		return nil, err
	}
	if c.Kind != KindSession {
		return nil, http.ErrNoCookie
	}
	return c, nil
}

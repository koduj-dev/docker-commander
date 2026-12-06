package api

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/koduj-dev/docker-commander/internal/auth"
	"github.com/koduj-dev/docker-commander/internal/store"
)

// credentials is the shape for login bodies (setup uses setupBody).
type credentials struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

// handleAuthStatus reports whether first-run setup is still required, so the
// frontend knows to show the setup wizard instead of the login screen.
func (s *Server) handleAuthStatus(w http.ResponseWriter, r *http.Request) {
	needs, err := s.auth.NeedsSetup(r.Context())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "status check failed")
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"needsSetup": needs})
}

// NOTE: login resolves credentials locally first; if a username has no local
// account (or is LDAP-provisioned) and LDAP is enabled, it authenticates via
// LDAP and provisions a local record. See auth.Service.Login.

// setupBody is the first-run payload: credentials plus the admin's choice of
// whether to enable 2FA right away or defer it (leaving it optional on
// localhost, to be turned on later from Settings).
type setupBody struct {
	Username  string `json:"username"`
	Password  string `json:"password"`
	Enable2FA bool   `json:"enable2fa"`
}

// handleSetup creates the first admin account and logs them straight in. If the
// admin chose to enable 2FA, the frontend then walks them through enrollment;
// if they deferred it, we turn on the localhost-no-2FA exemption so they aren't
// forced to enroll now.
func (s *Server) handleSetup(w http.ResponseWriter, r *http.Request) {
	var body setupBody
	if err := decodeJSON(r, &body); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid body")
		return
	}
	u, err := s.auth.Setup(r.Context(), body.Username, body.Password)
	if err != nil {
		switch {
		case errors.Is(err, auth.ErrSetupDone):
			writeErr(w, http.StatusConflict, "setup already completed")
		case errors.Is(err, auth.ErrWeakPassword), errors.Is(err, auth.ErrInvalidUsername):
			writeErr(w, http.StatusBadRequest, err.Error())
		default:
			writeErr(w, http.StatusInternalServerError, "setup failed")
		}
		return
	}
	// Deferring 2FA enables the localhost exemption so the admin can finish
	// setup without enrolling; they can require 2FA again from Settings.
	if !body.Enable2FA {
		if err := s.store.SetLocalhostNo2FA(r.Context(), true); err != nil {
			writeErr(w, http.StatusInternalServerError, "setup failed")
			return
		}
	}
	res, err := s.auth.Login(r.Context(), r.RemoteAddr, body.Username, body.Password, s.mfaExempt(r), sessionInfo(r))
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "login after setup failed")
		return
	}
	s.audit(r, "auth.setup", u.Username, "first admin created")
	s.setSessionCookie(w, r, res.Token, res.ExpiresAt)
	writeJSON(w, http.StatusOK, s.loginResponse(r, res))
}

// handleLogin verifies password and either logs in or starts the 2FA step.
func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	var body credentials
	if err := decodeJSON(r, &body); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid body")
		return
	}
	res, err := s.auth.Login(r.Context(), r.RemoteAddr, body.Username, body.Password, s.mfaExempt(r), sessionInfo(r))
	if err != nil {
		switch {
		case errors.Is(err, auth.ErrRateLimited):
			writeErr(w, http.StatusTooManyRequests, err.Error())
		default:
			writeErr(w, http.StatusUnauthorized, "invalid credentials")
		}
		return
	}
	if res.MFARequired {
		// Return the short-lived challenge token in the body; the browser keeps
		// it only for the immediate 2FA call.
		// Which second factors this account HAS, and separately whether this
		// connection can do a passkey ceremony at all.
		//
		// Keeping those apart matters: an account whose only factor is a passkey,
		// reached over plain HTTP, would otherwise be offered nothing — a 2FA screen
		// with no control on it and no explanation, which is a lockout that looks
		// like a bug. Now the screen can say what is wrong.
		methods := []string{}
		if res.User.TOTPEnabled {
			methods = append(methods, "totp")
		}
		hasPasskey := false
		if has, err := s.auth.HasPasskeys(r.Context(), res.User.ID); err == nil && has {
			hasPasskey = true
			methods = append(methods, "passkey")
		}
		_, secure := s.relyingParty(r)
		body := map[string]any{
			"mfaRequired": true, "mfaToken": res.Token, "methods": methods,
			"passkeyReady": hasPasskey && secure,
		}
		if hasPasskey && !secure {
			body["passkeyReason"] = auth.ErrPasskeyUnavailable.Error()
		}
		writeJSON(w, http.StatusOK, body)
		return
	}
	s.audit(r, "auth.login", res.User.Username, "password only")
	s.setSessionCookie(w, r, res.Token, res.ExpiresAt)
	writeJSON(w, http.StatusOK, s.loginResponse(r, res))
}

// verify2FABody carries the MFA challenge token and the user's TOTP code.
type verify2FABody struct {
	MFAToken string `json:"mfaToken"`
	Code     string `json:"code"`
}

// handleVerify2FA completes a login that required 2FA.
func (s *Server) handleVerify2FA(w http.ResponseWriter, r *http.Request) {
	var body verify2FABody
	if err := decodeJSON(r, &body); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid body")
		return
	}
	res, err := s.auth.VerifyMFA(r.Context(), r.RemoteAddr, body.MFAToken, body.Code, sessionInfo(r))
	if err != nil {
		// Audited because this is the last factor standing between an attacker
		// who already has the password and a session: unaudited, a brute-force
		// attempt leaves no trace at all. The username comes from the challenge
		// token, which is signed, so it cannot be used to write arbitrary names
		// into the log.
		if name := s.auth.ChallengeUsername(body.MFAToken); name != "" {
			s.audit(r, "auth.2fa.failed", name, "invalid code")
		}
		if errors.Is(err, auth.ErrRateLimited) {
			writeErr(w, http.StatusTooManyRequests, err.Error())
			return
		}
		writeErr(w, http.StatusUnauthorized, "invalid code")
		return
	}
	s.audit(r, "auth.login", res.User.Username, "password + 2fa")
	s.setSessionCookie(w, r, res.Token, res.ExpiresAt)
	writeJSON(w, http.StatusOK, s.loginResponse(r, res))
}

// handleMe returns the current user's profile, including their effective
// (after global feature flags) accessible sections and whether 2FA enrollment
// is enforced for this connection.
func (s *Server) handleMe(w http.ResponseWriter, r *http.Request) {
	c, _ := auth.ClaimsFrom(r.Context())
	u, err := s.store.UserByID(r.Context(), c.UserID)
	if err != nil {
		writeErr(w, http.StatusNotFound, "user not found")
		return
	}
	writeJSON(w, http.StatusOK, s.userView(r, u))
}

// userView shapes the authenticated user for the frontend (no secrets).
func (s *Server) userView(r *http.Request, u *store.User) map[string]any {
	return map[string]any{
		"id": u.ID, "username": u.Username, "role": u.Role,
		"email":    u.Email,
		"readOnly": u.ReadOnly, "totpEnabled": u.TOTPEnabled, "mfaEnabled": u.MFAEnabled,
		"passwordless": u.Passwordless,
		"authSource":   u.AuthSource,
		"createdAt":    u.CreatedAt, "lastLoginAt": u.LastLoginAt,
		"sections":    s.effectiveSections(r.Context(), u),
		"mfaEnforced": !s.mfaExempt(r),
	}
}

// effectiveSections is the set of menu sections a user may access: the globally
// enabled sections, intersected with the user's effective grants (admins get
// them all).
//
// The grants are the same ones checkAccess enforces: the account's own sections
// plus every role it holds. Reading only the account's own list hid any section
// that came from a role, so the server let the user in while the menu never
// showed the way there.
func (s *Server) effectiveSections(ctx context.Context, u *store.User) []string {
	disabled, _ := s.store.DisabledSections(ctx)
	enabled := make([]string, 0, len(store.Sections))
	for _, sec := range store.Sections {
		if !contains(disabled, sec) {
			enabled = append(enabled, sec)
		}
	}
	if u.IsAdmin() {
		return enabled
	}
	out := make([]string, 0, len(enabled))
	grants, err := s.store.EffectiveGrants(ctx, u)
	if err != nil {
		return out // fail closed: an empty menu, never a wider one
	}
	for _, sec := range enabled {
		if grants[sec].Granted {
			out = append(out, sec)
		}
	}
	return out
}

// mfaExempt reports whether 2FA may be skipped for this request: the admin has
// enabled the localhost exemption and the request comes from a loopback address.
func (s *Server) mfaExempt(r *http.Request) bool {
	on, _ := s.store.LocalhostNo2FA(r.Context())
	return on && isLoopback(r)
}

func contains(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

// isLoopback reports whether the request originates from a loopback address AND
// reached the server directly, with no proxy in the path.
//
// Both halves matter. r.RemoteAddr has been resolved by the clientIP middleware,
// which honours forwarded headers only from a configured trusted proxy — but
// that is not enough on its own here, because a proxy on the same machine is
// itself loopback. Two ways that bites: a proxy that forwards the client's own
// X-Forwarded-For unchanged (the nginx default, if you don't set it) lets a
// remote client claim 127.0.0.1; and a proxy that sends no forwarded header at
// all leaves every remote request looking loopback, since the peer is the local
// proxy. So a proxied request never qualifies, whatever the address says —
// "skip 2FA on localhost" has to mean the machine itself.
//
// "A proxy we were told about" is not enough to know a proxy is there: a proxy on
// the same machine that isn't listed in DC_TRUSTED_PROXIES connects from
// 127.0.0.1 like a local browser. What gives it away is that proxies add
// forwarding headers and browsers never do, so a loopback request carrying any
// of them is treated as proxied. A proxy that sends none can't be told apart at
// all; the docs say to list it, or to keep the exemption off behind a proxy.
func isLoopback(r *http.Request) bool {
	if viaTrustedProxy(r) || hasForwardingHeaders(r) {
		return false
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// forwardingHeaders are the headers a reverse proxy adds and a browser never
// sends on its own.
var forwardingHeaders = []string{
	"Forwarded", "X-Forwarded-For", "X-Forwarded-Host", "X-Forwarded-Proto",
	"X-Forwarded-Server", "X-Forwarded-Prefix", "X-Real-Ip", "Via",
}

// hasForwardingHeaders reports whether the request carries any of them. It is
// about presence, not value: Header.Get returns "" for an empty header too, so
// a client could send an empty "X-Forwarded-For:" through a proxy that keeps it
// and still pass as local.
func hasForwardingHeaders(r *http.Request) bool {
	for _, h := range forwardingHeaders {
		if len(r.Header.Values(h)) > 0 {
			return true
		}
	}
	return false
}

// sessionInfo describes the client for the session list the account later reads
// in its own profile. Both fields are attacker-controlled to some degree — the
// address can be a proxy, the user agent is whatever the client claims — so they
// are recognition aids, never an authorization input.
func sessionInfo(r *http.Request) auth.SessionInfo {
	// RemoteAddr is already the real client by this point: the clientIP middleware
	// rewrites it from X-Forwarded-For when the peer is a trusted proxy.
	ip := r.RemoteAddr
	if host, _, err := net.SplitHostPort(ip); err == nil {
		ip = host
	}
	return auth.SessionInfo{IP: ip, UserAgent: r.UserAgent()}
}

// handleLogout ends the session: it revokes the row AND clears the cookie.
//
// Clearing the cookie alone would only make the browser forget a token that
// still worked — which is exactly the token someone would have copied.
func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	if c, ok := auth.ClaimsFrom(r.Context()); ok {
		_ = s.store.DeleteSession(r.Context(), c.ID, c.UserID)
	}
	s.clearSessionCookie(w, r)
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// clearSessionCookie tells the browser to drop the session cookie. Shared by
// logout and by revoking the session you are currently using. It carries the
// same attributes as the cookie it replaces, Secure included.
func (s *Server) clearSessionCookie(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name: auth.SessionCookie, Value: "", Path: cookiePath(r), MaxAge: -1,
		HttpOnly: true, Secure: s.cookieSecure(r), SameSite: http.SameSiteStrictMode,
	})
}

// handleTOTPSetup begins 2FA enrollment and returns the QR + secret.
func (s *Server) handleTOTPSetup(w http.ResponseWriter, r *http.Request) {
	c, _ := auth.ClaimsFrom(r.Context())
	u, err := s.store.UserByID(r.Context(), c.UserID)
	if err != nil {
		writeErr(w, http.StatusUnauthorized, "unauthorized")
		return
	}

	// Re-pairing needs the password; first-time enrolment does not.
	//
	// Pairing a new authenticator replaces the second factor, so a session on its
	// own must not be enough — otherwise any session takeover (a shared machine, a
	// token pasted into a URL) becomes a permanent authenticator takeover: the
	// attacker pairs their own device and satisfies 2FA from then on, while the
	// owner's app quietly stops working.
	//
	// A first enrolment is different: there is nothing yet to protect, and the
	// first-run wizard walks straight into it.
	//
	// The test is "has ANY factor", not "has an authenticator app". Keying it on
	// TOTP meant an account whose only factor is a PASSKEY was treated as having
	// nothing to protect: a stolen session could pair its own authenticator app
	// without the password, and from then on the passkey was no longer what
	// protected the account. That is the exact takeover the paragraph above says
	// must not be possible.
	stepUp := false
	if u.MFAEnabled {
		var body struct {
			Password string `json:"password"`
		}
		// An empty body is a missing password, not a malformed request: it is the
		// shape an older client sends, and answering 400 there would say "your
		// request was wrong" about something that is simply a failed step-up.
		// Anything else in the body is still a client bug and still a 400.
		if err := decodeJSON(r, &body); err != nil && !errors.Is(err, io.EOF) {
			writeErr(w, http.StatusBadRequest, "invalid body")
			return
		}
		if err := s.auth.VerifyUserPassword(r.Context(), auth.StepUpKey(u.ID, c.ID), u, body.Password); err != nil {
			if errors.Is(err, auth.ErrRateLimited) {
				writeErr(w, http.StatusTooManyRequests, err.Error())
				return
			}
			s.audit(r, "auth.2fa.repair.denied", u.Username, "wrong password")
			writeErr(w, http.StatusForbidden, "password required to pair a new authenticator")
			return
		}
		stepUp = true
	}

	enr, err := s.auth.BeginTOTPEnrollment(r.Context(), c.UserID, stepUp)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "could not start enrollment")
		return
	}
	writeJSON(w, http.StatusOK, enr)
}

// handleTOTPEnable confirms enrollment with the first valid code.
func (s *Server) handleTOTPEnable(w http.ResponseWriter, r *http.Request) {
	c, _ := auth.ClaimsFrom(r.Context())
	var body struct {
		Code string `json:"code"`
		// What the owner calls this device. Theirs to choose, shown only back to
		// them; the store bounds and defaults it.
		Name string `json:"name"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid body")
		return
	}
	if err := s.auth.ConfirmTOTPEnrollment(r.Context(), c.UserID, body.Code, body.Name); err != nil {
		if errors.Is(err, auth.ErrTooManyFactors) {
			writeErr(w, http.StatusConflict, err.Error())
			return
		}
		// The account gained a second factor while this enrolment was in flight, so
		// the enrolment no longer carries enough authority to land. Says so plainly:
		// "invalid code" would send the owner hunting a clock-skew problem, and it is
		// worth auditing because the other way to arrive here is an attempt.
		if errors.Is(err, auth.ErrEnrollmentStale) {
			s.audit(r, "auth.2fa.repair.denied", c.Username, "enrolment predates the account's second factor")
			writeErr(w, http.StatusForbidden, err.Error())
			return
		}
		writeErr(w, http.StatusBadRequest, "invalid code")
		return
	}
	s.audit(r, "auth.2fa.enable", c.Username, "authenticator paired")
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// setSessionCookie writes the httpOnly session cookie, marked Secure whenever
// the connection is actually HTTPS (see cookieSecure).
func (s *Server) setSessionCookie(w http.ResponseWriter, r *http.Request, token string, exp time.Time) {
	http.SetCookie(w, &http.Cookie{
		Name:     auth.SessionCookie,
		Value:    token,
		Path:     cookiePath(r),
		Expires:  exp,
		HttpOnly: true,
		Secure:   s.cookieSecure(r),
		SameSite: http.SameSiteStrictMode,
	})
}

// cookiePath scopes the session cookie to the path prefix the UI is served
// under, so behind a shared host (https://example.com/dockercmd/) the browser
// doesn't hand the session to every other app on that host.
func cookiePath(r *http.Request) string {
	return requestPrefix(r) + "/"
}

// cookieSecure reports whether the session cookie may be marked Secure.
//
// Without the flag a browser sends the session JWT over any plaintext request to
// the same host — one stray http:// link, or an attacker who can inject one, is
// enough to hand over twelve hours of Docker control. SameSite=Strict does not
// help here: it constrains cross-site requests, not the scheme.
//
// It cannot be set unconditionally: a plain-HTTP loopback install (the default)
// would stop being able to log in at all, since the browser would refuse to send
// the cookie back. So it follows the actual transport — native TLS, or a trusted
// proxy that says it terminated TLS. X-Forwarded-Proto is honoured only from a
// configured trusted proxy, for the same reason the client IP is.
func (s *Server) cookieSecure(r *http.Request) bool {
	if r.TLS != nil || s.cfg.TLSCert != "" {
		return true
	}
	if !viaTrustedProxy(r) {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(firstHeaderValue(r, "X-Forwarded-Proto")), "https")
}

// firstHeaderValue returns the first comma-separated entry of a header, which is
// the one the outermost proxy set.
func firstHeaderValue(r *http.Request, name string) string {
	v := r.Header.Get(name)
	if i := strings.IndexByte(v, ','); i >= 0 {
		return v[:i]
	}
	return v
}

// loginResponse shapes the JSON returned on a successful login.
func (s *Server) loginResponse(r *http.Request, res *auth.LoginResult) map[string]any {
	return map[string]any{
		"user":      s.userView(r, res.User),
		"expiresAt": res.ExpiresAt,
	}
}

// handleSetMyEmail records the signed-in account's own alert address. Self-service
// and ungated: it only ever affects where that account's own alerts go, and the
// value is validated as an address before it is stored.
func (s *Server) handleSetMyEmail(w http.ResponseWriter, r *http.Request) {
	c, ok := auth.ClaimsFrom(r.Context())
	if !ok {
		writeErr(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	var b struct {
		Email string `json:"email"`
	}
	if err := decodeJSON(r, &b); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid body")
		return
	}
	email := strings.TrimSpace(b.Email)
	// Empty clears it, which is how a user opts out of prefilled recipients.
	if email != "" && !validEmail(email) {
		writeErr(w, http.StatusBadRequest, "that does not look like an e-mail address")
		return
	}
	if err := s.store.SetUserEmail(r.Context(), c.UserID, email); err != nil {
		writeErr(w, http.StatusInternalServerError, "could not save the address")
		return
	}
	s.audit(r, "user.email", c.Username, email)
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// handleChangeMyPassword changes the signed-in account's own password. It needs
// the current one, ends every other session and moves this one onto a new token.
// Ungated like the rest of /auth/me: it can only ever change the caller's account.
func (s *Server) handleChangeMyPassword(w http.ResponseWriter, r *http.Request) {
	c, ok := auth.ClaimsFrom(r.Context())
	if !ok {
		writeErr(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	u, err := s.store.UserByID(r.Context(), c.UserID)
	if err != nil {
		writeErr(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	var b struct {
		Current  string `json:"current"`
		Password string `json:"password"`
	}
	if err := decodeJSON(r, &b); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid body")
		return
	}
	res, err := s.auth.ChangeOwnPassword(r.Context(), auth.StepUpKey(u.ID, c.ID), u, b.Current, b.Password, sessionInfo(r))
	switch {
	case err == nil:
	case errors.Is(err, auth.ErrDirectoryPassword), errors.Is(err, auth.ErrWeakPassword):
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	case errors.Is(err, auth.ErrRateLimited):
		writeErr(w, http.StatusTooManyRequests, err.Error())
		return
	case errors.Is(err, auth.ErrInvalidCreds):
		s.audit(r, "auth.password.change.denied", u.Username, "wrong current password")
		writeErr(w, http.StatusForbidden, "your current password is not right")
		return
	default:
		writeErr(w, http.StatusInternalServerError, "could not change the password")
		return
	}
	s.audit(r, "auth.password.change", u.Username, "other sessions ended")
	s.setSessionCookie(w, r, res.Token, res.ExpiresAt)
	writeJSON(w, http.StatusOK, s.loginResponse(r, res))
}

// validEmail is a deliberately loose check: exactly one @, something either side,
// a dot in the domain, and no spaces. Anything stricter rejects addresses that are
// perfectly deliverable, and the real proof is the Send test button.
func validEmail(s string) bool {
	if strings.ContainsAny(s, " \t\r\n,;<>") {
		return false
	}
	at := strings.Index(s, "@")
	if at <= 0 || at != strings.LastIndex(s, "@") || at == len(s)-1 {
		return false
	}
	domain := s[at+1:]
	// A trailing dot is a valid FQDN root label, but in a hand-typed address it is
	// a typo far more often than intent — and a wrong address means alerts that
	// silently never arrive.
	if strings.HasPrefix(domain, ".") || strings.HasSuffix(domain, ".") {
		return false
	}
	return strings.Contains(domain, ".")
}

// handleMyAccess returns the caller's own roles and the resulting per-section
// grants, so the profile page can show where each permission comes from.
//
// Self-service and ungated: it reads nothing but the signed-in account. Role
// management stays admin-only — this exposes the roles a user already holds, not
// the ability to see or change any others.
func (s *Server) handleMyAccess(w http.ResponseWriter, r *http.Request) {
	c, ok := auth.ClaimsFrom(r.Context())
	if !ok {
		writeErr(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	u, err := s.store.UserByID(r.Context(), c.UserID)
	if err != nil {
		writeErr(w, http.StatusNotFound, "user not found")
		return
	}

	roles, err := s.store.RolesForUser(r.Context(), u.ID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "could not read your roles")
		return
	}
	roleOut := make([]map[string]any, 0, len(roles))
	for _, role := range roles {
		roleOut = append(roleOut, map[string]any{
			"id": role.ID, "name": role.Name, "description": role.Description,
			"builtin": role.Builtin, "sections": role.Sections, "hostIds": role.HostIDs,
		})
	}

	// The effective tree, with provenance. An admin bypasses the grant system
	// entirely, so say that rather than inventing a list that isn't consulted.
	type grantOut struct {
		Section string   `json:"section"`
		Write   bool     `json:"write"`
		From    []string `json:"from"`
		// AllHosts false means the grant is limited to Hosts (plus the local
		// daemon). Reported so the page can't imply reach the account hasn't got.
		AllHosts bool    `json:"allHosts"`
		Hosts    []int64 `json:"hosts"`
		// WriteAllHosts / WriteHosts are where Write applies. Write alone used to
		// imply every host in Hosts, which overstated a mixed grant.
		WriteAllHosts bool    `json:"writeAllHosts"`
		WriteHosts    []int64 `json:"writeHosts"`
	}
	out := map[string]any{
		"admin":    u.IsAdmin(),
		"readOnly": u.ReadOnly,
		"roles":    roleOut,
		"sections": u.Sections,
	}
	if u.IsAdmin() {
		// An admin bypasses grants, so there is no overlay to compute — but
		// "you can reach everything" is not something a reader can check. Send the
		// concrete list so the page can show WHAT everything is, rather than
		// asking them to take it on faith.
		hosts, err := s.store.ListHosts(r.Context())
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "could not list hosts")
			return
		}
		out["allSections"] = store.Sections
		out["hostCount"] = len(hosts)
		writeJSON(w, http.StatusOK, out)
		return
	}

	grants, err := s.store.EffectiveGrants(r.Context(), u)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "could not determine your permissions")
		return
	}
	// Provenance is recomputed here rather than returned by the store: the store
	// answers "may they?", this answers "and why?", which only the UI needs.
	sources := map[string][]string{}
	for _, sec := range u.Sections {
		if _, ok := grants[sec]; ok {
			sources[sec] = append(sources[sec], "your account")
		}
	}
	for _, role := range roles {
		for _, rs := range role.Sections {
			if _, ok := grants[rs.Section]; ok {
				sources[rs.Section] = append(sources[rs.Section], role.Name)
			}
		}
	}
	effective := make([]grantOut, 0, len(grants))
	for _, sec := range store.Sections { // stable, menu order
		g, ok := grants[sec]
		if !ok || !g.Granted {
			continue
		}
		hosts := make([]int64, 0, len(g.Hosts))
		for id := range g.Hosts {
			hosts = append(hosts, id)
		}
		sort.Slice(hosts, func(i, j int) bool { return hosts[i] < hosts[j] })
		writeHosts := make([]int64, 0, len(g.WriteHosts))
		for id := range g.WriteHosts {
			writeHosts = append(writeHosts, id)
		}
		sort.Slice(writeHosts, func(i, j int) bool { return writeHosts[i] < writeHosts[j] })
		effective = append(effective, grantOut{
			Section: sec, Write: g.Write, From: sources[sec],
			AllHosts: g.AllHosts, Hosts: hosts,
			WriteAllHosts: g.Write && g.WriteAllHosts, WriteHosts: writeHosts,
		})
	}
	out["effective"] = effective
	writeJSON(w, http.StatusOK, out)
}

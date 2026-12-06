// Package mcp exposes a remote, RBAC-gated Model Context Protocol server over
// the application's existing HTTP listener.
//
// Security model (this is load-bearing — read before adding tools):
//
//   - OFF by default. The whole feature is mounted only when DC_MCP_ENABLED is
//     set; when off, none of these routes exist and the server returns a bare
//     404 with no hint the capability is present.
//   - Every request carries a bearer token, resolved to a LIVE user on every
//     single request (never cached), so revoking a token or a section in the
//     admin UI takes effect immediately.
//   - Tools are an explicit ALLOWLIST of narrow operations. This is never a
//     passthrough to the Docker API. There is deliberately no tool that reads
//     arbitrary files, exports/saves images, execs into containers, or browses
//     volume contents — those exfiltration vectors simply do not exist here.
//   - Secret-bearing fields (notably container environment variables) are
//     omitted from tool output.
//   - Each tool declares (section, write). Effective access is the token's
//     narrowing (an optional sections subset + a read-only flag) AND the live
//     user's RBAC via CheckAccess. A token can only ever shrink a user's rights.
package mcp

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/auth"
	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/modelcontextprotocol/go-sdk/oauthex"

	"github.com/koduj-dev/docker-commander/internal/docker"
	"github.com/koduj-dev/docker-commander/internal/history"
	"github.com/koduj-dev/docker-commander/internal/store"
)

// OAuth scopes advertised by both the protected-resource metadata and the
// authorization server, kept in one place so the two documents never disagree.
const (
	ScopeFull     = "mcp"
	ScopeReadOnly = "mcp:read"
)

// CheckAccessFunc is the host application's RBAC gate (api.Server.checkAccess).
// A nil error means the user may act on section with the given write intent, on
// the Docker host named by hostID (0 = the local daemon).
type CheckAccessFunc func(ctx context.Context, u *store.User, section string, write bool, hostID int64) error

// ManagedProject is a Compose project the application manages and can deploy.
// ProjectPreview is what deploying a managed project would change.
type ProjectPreview struct {
	Project   string                 `json:"project,omitempty"`
	Valid     bool                   `json:"valid"`
	Error     string                 `json:"error,omitempty"`
	Services  []docker.ServiceSpec   `json:"services,omitempty"`
	Running   []docker.ServiceSpec   `json:"running,omitempty"`
	Changes   []docker.ServiceChange `json:"changes,omitempty"`
	Unchanged int                    `json:"unchanged,omitempty"`
	// Active is len(Changes) minus any marked Ignored (reviewed, accepted
	// drift) — what still actually needs attention.
	Active int `json:"active,omitempty"`
}

type ManagedProject struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
	Slug string `json:"slug"`
	// HostID is the Docker host the project deploys to (0 = the local daemon).
	// Carried so the tool layer can drop projects on hosts the caller may not
	// reach — the store row has it, and without it here the filter would have to
	// re-read every project.
	HostID   int64 `json:"hostId"`
	Deployed bool  `json:"deployed"`
}

// Deps are the host-application dependencies the MCP server needs. The api
// package wires these from the running Server so there is no import cycle.
type Deps struct {
	Store       *store.Store
	Docker      *docker.Manager
	History     history.Store
	CheckAccess CheckAccessFunc
	Version     string

	// Managed-project control. These are provided by the host application
	// (api.Server) because deploy/down run the `docker compose` CLI against the
	// app's own project directories. Any may be nil, in which case the matching
	// tool reports the feature as unavailable.
	ListProjects  func(ctx context.Context) ([]ManagedProject, error)
	DeployProject func(ctx context.Context, id int64, profiles []string, confirmPolicyWarnings bool) (string, error)
	DownProject   func(ctx context.Context, id int64) (string, error)
	// BeginStackOp claims the managed project that deploys a stack, if one
	// does, so a stack action waits its turn like the project's own deploy or
	// restore. Returns the release, or an error when the project is busy (or
	// it can't be told). nil means no projects are managed: nothing to claim.
	BeginStackOp func(ctx context.Context, hostID int64, stack, what string) (release func(), err error)
	// PreviewProject reports what a deploy would change, without deploying.
	PreviewProject func(ctx context.Context, id int64) (ProjectPreview, error)

	// ResourceURL is the canonical absolute URI of the /mcp endpoint
	// (e.g. https://host/mcp); empty when no public URL is configured.
	ResourceURL string
	// MetadataURL is the absolute URL of the protected-resource metadata doc.
	MetadataURL string
	// IssuerURL is the OAuth authorization-server issuer (the public base URL).
	IssuerURL string
	// SigningKey signs and verifies OAuth access tokens (HS256). Dedicated to
	// MCP — separate from the app session secret. Nil disables the OAuth/JWT
	// path (API-token bearer auth still works).
	SigningKey []byte
}

// handler bundles deps behind the SDK server and the bearer verifier.
type handler struct {
	deps Deps
	// limiter caps how fast one identity can make changes. See ratelimit.go.
	limiter *controlLimiter
}

// newHandler builds the tool handler. The single construction point for both
// Handlers and the tests, so the limiter cannot be present in production and
// quietly absent from everything that checks the behaviour.
func newHandler(d Deps) *handler {
	return &handler{deps: d, limiter: newControlLimiter()}
}

// principal is the request-scoped identity resolved from a bearer token: the
// live user plus the token's narrowing constraints.
type principal struct {
	user   *store.User
	roOnly bool     // token forces read-only on top of the user's own flag
	scopes []string // when non-empty, restrict to this subset of sections
	hosts  []int64  // when non-empty, restrict to this subset of Docker hosts
	ip     string
}

// principalKey stores the *principal inside TokenInfo.Extra.
const principalKey = "dc.principal"

// errEmptyContainer is returned when a control tool is called without a target.
var errEmptyContainer = errors.New("container_id is required")

// errProjectsUnavailable is returned when managed-project control is not wired.
var errProjectsUnavailable = errors.New("managed-project control is not available on this server")

// errInvalidProject is returned when a project tool is called without a valid id.
var errInvalidProject = errors.New("project_id must be a positive id from list_managed_projects")

// Handlers builds the HTTP handlers for the MCP feature: the bearer-gated /mcp
// transport and the protected-resource metadata document. The caller mounts
// these only when MCP is enabled.
func (d Deps) Handlers() (mcpHandler, metadataHandler http.Handler) {
	h := newHandler(d)

	srv := mcpsdk.NewServer(&mcpsdk.Implementation{
		Name:    "docker-commander",
		Title:   "Docker Commander",
		Version: d.Version,
	}, nil)
	h.registerReadTools(srv)
	h.registerAlertTools(srv)
	h.registerMaintenanceTools(srv)
	h.registerDiagnosticTools(srv)
	h.registerParityTools(srv)
	h.registerPreviewTool(srv)
	h.registerControlTools(srv)
	h.registerResources(srv)
	h.registerPrompts(srv)

	streamable := mcpsdk.NewStreamableHTTPHandler(
		func(*http.Request) *mcpsdk.Server { return srv },
		// Disable the SDK's loopback/DNS-rebinding guard: it 403s when the server
		// listens on 127.0.0.1 but the Host header is a public domain — exactly
		// the reverse-proxy setup this feature targets. The guard defends against
		// browser DNS-rebinding with ambient auth; /mcp has none (bearer only, no
		// cookies), so disabling it gains an attacker nothing.
		&mcpsdk.StreamableHTTPOptions{DisableLocalhostProtection: true})

	gated := auth.RequireBearerToken(h.verifyToken, &auth.RequireBearerTokenOptions{
		ResourceMetadataURL: d.MetadataURL,
	})(withHostRecorder(streamable))

	meta := auth.ProtectedResourceMetadataHandler(&oauthex.ProtectedResourceMetadata{
		Resource:               d.ResourceURL,
		AuthorizationServers:   issuers(d.IssuerURL),
		ScopesSupported:        []string{ScopeFull, ScopeReadOnly},
		BearerMethodsSupported: []string{"header"},
		ResourceName:           "Docker Commander",
	})
	return gated, meta
}

func issuers(issuer string) []string {
	if issuer == "" {
		return nil
	}
	return []string{issuer}
}

// verifyToken implements auth.TokenVerifier. It hashes the presented secret,
// looks up a live, non-revoked, non-expired API token, loads its owning user,
// and packs a request-scoped principal into the returned TokenInfo. Failures
// collapse to ErrInvalidToken so the caller cannot distinguish "unknown token"
// from "revoked" from "expired".
func (h *handler) verifyToken(ctx context.Context, token string, req *http.Request) (*auth.TokenInfo, error) {
	// OAuth access-token (JWT) path, tried first when OAuth is configured. A JWS
	// has exactly two dots; only accept it if it fully verifies (signature, alg,
	// expiry, audience), otherwise fall through to the opaque-token path.
	if len(h.deps.SigningKey) > 0 && h.deps.ResourceURL != "" && strings.Count(token, ".") == 2 {
		if uid, cid, sid, ro, exp, err := parseAccessToken(h.deps.SigningKey, h.deps.ResourceURL, token); err == nil {
			u, uerr := h.deps.Store.UserByID(ctx, uid)
			if uerr != nil {
				return nil, auth.ErrInvalidToken
			}
			// The issuing client must still be registered. A signed token is
			// otherwise good until it expires, so without this, removing a
			// connector purges its codes and refresh tokens but leaves whatever
			// access token it already holds working for up to AccessTokenTTL —
			// "revoked" that quietly means "revoked in fifteen minutes".
			if cid != "" {
				if _, cerr := h.deps.Store.OAuthClientByID(ctx, cid); cerr != nil {
					return nil, auth.ErrInvalidToken
				}
			}
			// The specific SESSION must still exist too — narrower than the
			// client check above, this is what lets one connector session be
			// revoked (e.g. a stolen token, or just "sign this one out")
			// without touching the client's other sessions or removing the
			// client itself. Revoking a session also deletes its refresh
			// token in the same transaction, so this check and the refresh
			// grant failing closed together are what make "revoked" mean now,
			// not "in up to fifteen minutes".
			if sid != "" {
				ok, serr := h.deps.Store.MCPOAuthSessionExists(ctx, sid, uid)
				if serr != nil || !ok {
					return nil, auth.ErrInvalidToken
				}
			}
			return h.tokenInfo(u, &principal{user: u, roOnly: ro, ip: clientIP(req)}, exp), nil
		}
	}

	// Opaque API-token path.
	sum := sha256.Sum256([]byte(token))
	tok, err := h.deps.Store.APITokenByHash(ctx, hex.EncodeToString(sum[:]))
	if err != nil || tok.Expired() {
		return nil, auth.ErrInvalidToken
	}
	u, err := h.deps.Store.UserByID(ctx, tok.UserID)
	if err != nil {
		return nil, auth.ErrInvalidToken
	}
	_ = h.deps.Store.TouchAPIToken(ctx, tok.ID) // best-effort last-used stamp

	// The SDK rejects a zero Expiration; for never-expiring tokens, hand it a
	// far-future instant. Real expiry is still enforced via tok.Expired() above.
	exp := tok.ExpiresAt
	if exp.IsZero() {
		exp = time.Now().Add(100 * 365 * 24 * time.Hour)
	}
	return h.tokenInfo(u, &principal{user: u, roOnly: tok.ReadOnly, scopes: tok.Sections, hosts: tok.HostIDs, ip: clientIP(req)}, exp), nil
}

// tokenInfo packs a resolved principal into the SDK's TokenInfo envelope.
func (h *handler) tokenInfo(u *store.User, p *principal, exp time.Time) *auth.TokenInfo {
	return &auth.TokenInfo{
		UserID:     strconv.FormatInt(u.ID, 10),
		Expiration: exp,
		Extra:      map[string]any{principalKey: p},
	}
}

// narrowed applies the token's own constraints — a token can only ever reduce
// its owner's rights. It runs BEFORE the user-level RBAC check, so a read-only
// or section-scoped token is rejected even for an admin owner.
func (p *principal) narrowed(section string, write bool, hostID int64) error {
	if write && p.roOnly {
		return errors.New("this token is read-only")
	}
	if len(p.scopes) > 0 && !contains(p.scopes, section) {
		return errors.New("this token is not scoped for the " + section + " section")
	}
	// Host narrowing, same rule as sections: an empty list is no restriction, and
	// the local daemon is always reachable. A token minted before its owner's
	// scope shrank still can't outrun the user-level check that follows.
	if hostID != 0 && len(p.hosts) > 0 && !containsID(p.hosts, hostID) {
		return errors.New("this token is not scoped for that host")
	}
	return nil
}

// containsID reports whether ids holds id.
func containsID(ids []int64, id int64) bool {
	for _, x := range ids {
		if x == id {
			return true
		}
	}
	return false
}

// principalFromExtra extracts the request-scoped principal placed by the bearer
// verifier. The streamable transport delivers the per-request TokenInfo via
// RequestExtra (NOT via the handler's context), so we read it from there; this
// also means the principal is re-resolved on every HTTP request, so a revoked
// token or section stops working immediately. It is shared by tool and resource
// handlers (both carry a RequestExtra).
func principalFromExtra(re *mcpsdk.RequestExtra) *principal {
	if re == nil || re.TokenInfo == nil {
		return nil
	}
	p, _ := re.TokenInfo.Extra[principalKey].(*principal)
	return p
}

// authorizeExtra is the shared gate. It applies the token's narrowing first (a
// token can only reduce rights) and then the live user RBAC. It returns the
// principal so write tools can audit under the acting user.
func (h *handler) authorizeExtra(ctx context.Context, re *mcpsdk.RequestExtra, section string, write bool, hostID int64) (*principal, error) {
	return h.authorizeCharged(ctx, re, section, write, hostID, write)
}

// unknownHostID stands for "a host we can't name" — a metrics series recorded
// without one, say. No host row has this id, so only an unscoped grant (or an
// admin) on an un-narrowed token passes the host check for it. It is positive on
// purpose: authorizeCharged maps negative ids to the local daemon, which every
// scope includes.
const unknownHostID int64 = math.MaxInt64

// authorizeCharged is authorizeExtra with the rate-limit charge made explicit.
// charge is only ever true for a write; see recheck for when it is false.
func (h *handler) authorizeCharged(ctx context.Context, re *mcpsdk.RequestExtra, section string, write bool, hostID int64, charge bool) (*principal, error) {
	// A tool aimed at a remote host names it in the audit even when it fails
	// before reaching Docker (a rate limit, a bad argument): an entry with no
	// host is shown to every reader of the audit log. The local daemon needs no
	// mark, as it is in every reader's scope anyway.
	if hostID > 0 && hostID != unknownHostID {
		docker.RecordHost(ctx, hostID)
	}
	p := principalFromExtra(re)
	if p == nil {
		return nil, errors.New("unauthenticated")
	}
	// A non-positive host_id is the local daemon (docker.Manager.Client's rule).
	// Normalise before both checks so a tool arg of -1 isn't refused as an unknown
	// host while the call would have been served locally.
	if hostID < 0 {
		hostID = 0
	}
	if err := p.narrowed(section, write, hostID); err != nil {
		return nil, err
	}
	if err := h.deps.CheckAccess(ctx, p.user, section, write, hostID); err != nil {
		return nil, err
	}
	// Last, and only for changes: the blast-radius cap. It runs AFTER the
	// permission checks so a denied call never spends anyone's allowance —
	// otherwise a caller probing for what it may do would throttle the user it is
	// impersonating, and the refusals it collected would look like a rate limit
	// rather than the authorization failures they are.
	//
	// One unit per operation. An operation that checks a second scope after its
	// first authorize (the project's own host, the alert's own host) does that
	// with recheck, which charges nothing: the ceiling counts changes, not checks.
	if write && charge {
		ok, firstTrip := h.limiter.allow(p.user.ID)
		if !ok {
			if firstTrip {
				// Hitting the ceiling is not normal operation. Whatever caused it —
				// a model in a loop or someone using a stolen token — this is the
				// line an operator needs to find afterwards.
				h.audit(ctx, p, "mcp.ratelimit", section, "control rate limit reached via MCP; changes refused")
			}
			return nil, errControlRateLimited()
		}
	}
	return p, nil
}

// recheck runs every permission check of authorize but spends no rate-limit
// unit. For a second scope check inside an operation whose first authorize
// already charged it. Never the only gate of a write: that one must be
// authorize, or the write is not rate limited at all.
func (h *handler) recheck(ctx context.Context, req *mcpsdk.CallToolRequest, section string, write bool, hostID int64) error {
	_, err := h.authorizeCharged(ctx, req.Extra, section, write, hostID, false)
	return err
}

// authorize gates a tool call. Thin wrapper over authorizeExtra. hostID is the
// tool's host_id argument — 0 when the tool doesn't target a host.
func (h *handler) authorize(ctx context.Context, req *mcpsdk.CallToolRequest, section string, write bool, hostID int64) (*principal, error) {
	return h.authorizeExtra(ctx, req.Extra, section, write, hostID)
}

// audit records a mutating tool call under the acting user. Best-effort.
//
// The host is the one the call reached: docker.Manager.Client records it in the
// request's recorder (installed by withHostRecorder). The host scopes who may
// read the entry, so a call that reached no daemon is recorded with 0, "no host".
func (h *handler) audit(ctx context.Context, p *principal, action, target, detail string) {
	hostID, _ := docker.HostRecorderFrom(ctx).Host()
	h.auditOn(p, hostID, action, target, detail)
}

// auditOn is audit with the host given explicitly.
func (h *handler) auditOn(p *principal, hostID int64, action, target, detail string) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_ = h.deps.Store.Audit(ctx, store.AuditEntry{
		UserID: p.user.ID, Username: p.user.Username,
		Action: action, Target: target, Detail: detail, IP: p.ip, HostID: hostID,
	})
}

// projectDaemonHost is the host a project deploys to, with the local daemon (a
// project HostID of 0) named by its own id so the entry doesn't read as hostless.
func (h *handler) projectDaemonHost(ctx context.Context, projectID int64) int64 {
	proj, err := h.deps.Store.ProjectByID(ctx, projectID)
	if err != nil {
		return 0
	}
	if proj.HostID > 0 {
		return proj.HostID
	}
	id, err := h.deps.Store.LocalHostID(ctx)
	if err != nil {
		return 0
	}
	return id
}

// daemonHost names a Docker host where 0 means the local daemon: that host, or
// the local host's own id, so an audit entry doesn't read as "no host".
func (h *handler) daemonHost(ctx context.Context, hostID int64) int64 {
	if hostID > 0 {
		return hostID
	}
	if id, err := h.deps.Store.LocalHostID(ctx); err == nil {
		return id
	}
	return 0
}

// withHostRecorder gives every MCP request a recorder for audit to read.
func withHostRecorder(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, _ := docker.WithHostRecorder(r.Context())
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// Note on errors: a typed tool handler that returns a non-nil Go error is
// turned by the SDK into a tool-level result with IsError set and the message
// as content (not a protocol error), so the model sees the reason and can
// adapt. Denials and failures therefore just `return nil, zero, err`.

func contains(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

func clientIP(r *http.Request) string {
	if r == nil {
		return "mcp"
	}
	return r.RemoteAddr
}

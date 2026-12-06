package api

import (
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/golang-jwt/jwt/v5"

	"github.com/koduj-dev/docker-commander/internal/auth"
	"github.com/koduj-dev/docker-commander/internal/config"
)

// Every WebSocket in this package must be tied to its session (GHSA-vxg7-3xw7-pw53).
// Only /api/ws re-checked at first; exec shells, events and pulls kept running
// after a revocation. acceptWS owns that, so this pins that nothing else calls
// websocket.Accept, and that the helper is actually used.
func TestEveryWebSocketGoesThroughAcceptWS(t *testing.T) {
	fset := token.NewFileSet()
	files, _ := filepath.Glob("*.go")
	accepts, helperCalls := 0, 0
	var stray []string
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, f, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range file.Decls {
			fn, ok := d.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				sel, ok := call.Fun.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				if x, ok := sel.X.(*ast.Ident); ok && x.Name == "websocket" && sel.Sel.Name == "Accept" {
					accepts++
					if fn.Name.Name != "acceptWS" {
						stray = append(stray, fset.Position(call.Pos()).String()+" in "+fn.Name.Name)
					}
				}
				if sel.Sel.Name == "acceptWS" {
					helperCalls++
				}
				return true
			})
		}
	}
	if accepts == 0 || helperCalls == 0 {
		t.Fatalf("found %d websocket.Accept and %d acceptWS calls — the scan is no longer seeing the handlers", accepts, helperCalls)
	}
	if len(stray) > 0 {
		t.Errorf("SECURITY: WebSocket(s) accepted outside acceptWS, so they outlive a revoked session:\n  %s",
			strings.Join(stray, "\n  "))
	}
	// /api/ws, exec, events, pull, push, bulk pull.
	if helperCalls < 6 {
		t.Errorf("only %d acceptWS call sites; expected every WebSocket handler (6)", helperCalls)
	}
}

// fakeEpochs answers SessionState's two reads; failing makes it a store error.
type fakeEpochs struct {
	mu      sync.Mutex
	failing int // this many next calls fail
	gone    bool
	// hang makes SessionEpoch block until its context ends; hangHard makes
	// it ignore the context and block until release closes (a driver call
	// that doesn't honour its deadline).
	hang     bool
	hangHard chan struct{}
}

func (f *fakeEpochs) SessionEpoch(ctx context.Context, _ int64) (int64, error) {
	if f.hangHard != nil {
		<-f.hangHard
		return 0, errors.New("released")
	}
	if f.hang {
		<-ctx.Done()
		return 0, ctx.Err()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failing > 0 {
		f.failing--
		return 0, errors.New("database is locked")
	}
	return 0, nil
}
func (f *fakeEpochs) SessionExists(context.Context, string, int64) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return !f.gone, nil
}
func (f *fakeEpochs) TouchSession(context.Context, string) error { return nil }

// acceptWSServer serves one socket through acceptWS with fixed claims and
// reports how the server ended it.
func acceptWSServer(t *testing.T, epochs *fakeEpochs, claims *auth.Claims) *websocket.Conn {
	t.Helper()
	old := wsSessionRecheck
	wsSessionRecheck = 20 * time.Millisecond
	t.Cleanup(func() { wsSessionRecheck = old })
	srv := &Server{cfg: config.Config{}, mw: auth.NewMiddleware(nil, epochs)}
	hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r = r.WithContext(auth.WithClaims(r.Context(), claims))
		conn, ctx, stop, err := srv.acceptWS(w, r, nil)
		if err != nil {
			return
		}
		defer stop()
		defer conn.CloseNow()
		<-ctx.Done()
	}))
	t.Cleanup(hs.Close)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(hs.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.CloseNow() })
	return conn
}

func liveClaims() *auth.Claims {
	return &auth.Claims{UserID: 1, Kind: auth.KindSession, RegisteredClaims: jwt.RegisteredClaims{
		ID: "sess", ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour)),
	}}
}

// closedWithin reports the server's close status if the socket ends within d.
func closedWithin(conn *websocket.Conn, d time.Duration) (websocket.StatusCode, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), d)
	defer cancel()
	for {
		if _, _, err := conn.Read(ctx); err != nil {
			if ctx.Err() != nil {
				return 0, false
			}
			return websocket.CloseStatus(err), true
		}
	}
}

// An open socket must not outlive its JWT: the claims are fixed at upgrade.
func TestPen_WS_SocketEndsWhenTheTokenExpires(t *testing.T) {
	c := liveClaims()
	// NumericDate has one-second precision, so +2s is at least +1s from now.
	c.ExpiresAt = jwt.NewNumericDate(time.Now().Add(2 * time.Second))
	conn := acceptWSServer(t, &fakeEpochs{}, c)
	start := time.Now()
	code, ok := closedWithin(conn, 4*time.Second)
	if !ok || code != websocket.StatusPolicyViolation {
		t.Fatalf("SECURITY: a socket outlived its token (closed=%v code=%v)", ok, code)
	}
	// One read, timed (a read that times out closes the socket itself): it must
	// not have closed while the token was still valid.
	if time.Since(start) < 500*time.Millisecond {
		t.Errorf("closed after %v, while the token was still valid", time.Since(start))
	}
}

// A brief store hiccup must not cut every open shell; a dead session must.
func TestWS_TransientStoreErrorsDoNotCloseTheSocket(t *testing.T) {
	conn := acceptWSServer(t, &fakeEpochs{failing: wsSessionMaxErrors - 1}, liveClaims())
	// A timeout here is the pass (the read's own timeout then closes the socket).
	if code, ok := closedWithin(conn, 300*time.Millisecond); ok {
		t.Errorf("a socket was closed (%v) after %d transient store errors", code, wsSessionMaxErrors-1)
	}
}

func TestWS_PersistentStoreErrorsCloseTheSocketEventually(t *testing.T) {
	conn := acceptWSServer(t, &fakeEpochs{failing: 1 << 30}, liveClaims())
	if code, ok := closedWithin(conn, 2*time.Second); !ok || code != websocket.StatusPolicyViolation {
		t.Errorf("SECURITY: a socket whose session can never be verified stayed open (closed=%v code=%v)", ok, code)
	}
}

// Codex review 2026-12-06 #12: a session check that hangs must count as a
// failed check. It used to wait on the socket's own context, so one stuck query
// stopped the watchdog for as long as the socket lived.
func TestPen_WS_HungSessionCheckCountsAsAFailure(t *testing.T) {
	old := wsSessionCheckTimeout
	wsSessionCheckTimeout = 30 * time.Millisecond
	t.Cleanup(func() { wsSessionCheckTimeout = old })
	conn := acceptWSServer(t, &fakeEpochs{hang: true}, liveClaims())
	if code, ok := closedWithin(conn, 2*time.Second); !ok || code != websocket.StatusPolicyViolation {
		t.Errorf("SECURITY: a socket whose session check hangs stayed open (closed=%v code=%v)", ok, code)
	}
}

// Even a store call that ignores its deadline must not keep a socket open past
// its token's expiry.
func TestPen_WS_ExpiryHoldsEvenIfTheCheckNeverReturns(t *testing.T) {
	c := liveClaims()
	c.ExpiresAt = jwt.NewNumericDate(time.Now().Add(2 * time.Second))
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	conn := acceptWSServer(t, &fakeEpochs{hangHard: release}, c)
	if code, ok := closedWithin(conn, 4*time.Second); !ok || code != websocket.StatusPolicyViolation {
		t.Errorf("SECURITY: a socket outlived its token while the session check hung (closed=%v code=%v)", ok, code)
	}
}

func TestPen_WS_RevokedSessionClosesTheSocket(t *testing.T) {
	conn := acceptWSServer(t, &fakeEpochs{gone: true}, liveClaims())
	if code, ok := closedWithin(conn, 2*time.Second); !ok || code != websocket.StatusPolicyViolation {
		t.Errorf("SECURITY: a revoked session's socket stayed open (closed=%v code=%v)", ok, code)
	}
}

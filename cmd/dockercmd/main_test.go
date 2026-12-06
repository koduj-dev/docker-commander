package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"go/ast"
	"go/parser"
	"go/token"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/acme"
	"golang.org/x/crypto/acme/autocert"

	"github.com/koduj-dev/docker-commander/internal/backup"
	"github.com/koduj-dev/docker-commander/internal/config"
	"github.com/koduj-dev/docker-commander/internal/store"
)

func TestConfirmElevate(t *testing.T) {
	cases := map[string]bool{
		"y\n":       true,
		"Y\n":       true,
		"yes\n":     true,
		"YES\n":     true,
		"  y  \n":   true,
		"n\n":       false,
		"no\n":      false,
		"\n":        false, // plain Enter = the "N" default
		"garbage\n": false,
		"":          false, // EOF with nothing typed
	}
	for input, want := range cases {
		var out bytes.Buffer
		got := confirmElevate(errors.New("cannot write to /usr/local/bin: permission denied"), &out, strings.NewReader(input))
		if got != want {
			t.Errorf("confirmElevate(%q) = %v, want %v", input, got, want)
		}
		if !strings.Contains(out.String(), "permission denied") {
			t.Errorf("prompt should surface the underlying error, got: %q", out.String())
		}
	}
}

func TestLoadOrCreateSecret(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()

	a, err := loadOrCreateSecret(ctx, st, "k")
	if err != nil || len(a) != 32 {
		t.Fatalf("first call should generate a 32-byte secret: len=%d err=%v", len(a), err)
	}
	b, err := loadOrCreateSecret(ctx, st, "k")
	if err != nil {
		t.Fatal(err)
	}
	if string(a) != string(b) {
		t.Error("subsequent calls must return the persisted secret")
	}
	// JWT helper wraps the generic one with a fixed key.
	if s, err := loadOrCreateJWTSecret(ctx, st); err != nil || len(s) != 32 {
		t.Errorf("jwt secret: len=%d err=%v", len(s), err)
	}
}

func TestServeWebFS(t *testing.T) {
	// Production: the embedded dist is returned and contains index.html.
	dist := serveWebFS(config.Config{})
	if dist == nil {
		t.Fatal("expected embedded web assets in non-dev mode")
	}
	if _, err := dist.Open("index.html"); err != nil {
		t.Errorf("embedded dist should contain index.html: %v", err)
	}
	// Dev mode hands the UI to Vite, so no embedded FS is served.
	if serveWebFS(config.Config{Dev: true}) != nil {
		t.Error("dev mode should not serve embedded assets")
	}
}

func TestLogStartup(t *testing.T) {
	// Smoke test: it only logs, so we just make sure both branches run cleanly.
	logStartup(config.Config{Addr: "127.0.0.1:8080", DataDir: "/tmp/dc"})
	logStartup(config.Config{Addr: "127.0.0.1:8080", DataDir: "/tmp/dc", Dev: true})
}

// withArgs swaps os.Args for the duration of fn (the standalone-action helpers
// scan os.Args directly).
func withArgs(args []string, fn func()) {
	old := os.Args
	defer func() { os.Args = old }()
	os.Args = append([]string{"dockercmd"}, args...)
	fn()
}

func TestStandaloneActionArgs(t *testing.T) {
	withArgs([]string{"--version"}, func() {
		if !wantsVersion() {
			t.Error("--version should be recognised")
		}
	})
	withArgs([]string{"version"}, func() {
		if !wantsVersion() {
			t.Error("bare `version` subcommand should be recognised")
		}
	})
	withArgs([]string{"--self-upgrade", "--check"}, func() {
		up, checkOnly := wantsSelfUpgrade()
		if !up || !checkOnly {
			t.Errorf("--self-upgrade --check: up=%v checkOnly=%v", up, checkOnly)
		}
		if wantsVersion() {
			t.Error("--self-upgrade is not a version request")
		}
	})
	withArgs([]string{"--install-service"}, func() {
		if got := serviceAction(); got != "install" {
			t.Errorf("serviceAction = %q, want install", got)
		}
	})
	// Args after `--` must be ignored.
	withArgs([]string{"--", "--version"}, func() {
		if wantsVersion() {
			t.Error("--version after `--` should be ignored")
		}
	})
	// Plain server start: no action.
	withArgs([]string{"-port", "9000"}, func() {
		if wantsVersion() || serviceAction() != "" {
			t.Error("a normal server invocation should not match any standalone action")
		}
	})
}

func TestWantsMakeCerts(t *testing.T) {
	withArgs([]string{"--make-certs", "example.lan", "10.0.0.5"}, func() {
		yes, hosts := wantsMakeCerts()
		if !yes || len(hosts) != 2 || hosts[0] != "example.lan" || hosts[1] != "10.0.0.5" {
			t.Errorf("--make-certs host1 host2: yes=%v hosts=%v", yes, hosts)
		}
	})
	withArgs([]string{"--make-certs"}, func() {
		if yes, hosts := wantsMakeCerts(); !yes || len(hosts) != 0 {
			t.Errorf("--make-certs alone: yes=%v hosts=%v", yes, hosts)
		}
	})
	// Hostname collection stops at the first flag.
	withArgs([]string{"--make-certs", "host", "-data-dir", "/x"}, func() {
		if _, hosts := wantsMakeCerts(); len(hosts) != 1 || hosts[0] != "host" {
			t.Errorf("hosts should stop at the first flag, got %v", hosts)
		}
	})
	withArgs([]string{"-port", "9000"}, func() {
		if yes, _ := wantsMakeCerts(); yes {
			t.Error("a normal server invocation should not trigger --make-certs")
		}
	})
}

func TestUsageListsStandaloneActions(t *testing.T) {
	var buf bytes.Buffer
	old := flag.CommandLine.Output()
	flag.CommandLine.SetOutput(&buf)
	defer flag.CommandLine.SetOutput(old)

	usage()
	out := buf.String()
	for _, want := range []string{"--version", "--make-certs", "--self-upgrade", "--install-service", "--uninstall-service", "--service-status"} {
		if !strings.Contains(out, want) {
			t.Errorf("usage() output is missing the %q action:\n%s", want, out)
		}
	}
}

// TestManPageDocumentsActions ensures the standalone actions stay documented in
// the man page (the config package test covers the flags).
func TestManPageDocumentsActions(t *testing.T) {
	man, err := os.ReadFile("../../deploy/dockercmd.1")
	if err != nil {
		t.Fatalf("read deploy/dockercmd.1: %v", err)
	}
	manStr := string(man)
	for _, want := range []string{"version", "make-certs", "self-upgrade", "install-service", "uninstall-service", "service-status"} {
		if !strings.Contains(manStr, want) {
			t.Errorf("action %q is not documented in deploy/dockercmd.1", want)
		}
	}
}

// The backup line quotes a size to an operator, and this project writes MiB/GiB
// everywhere else. Dividing by 1024 while printing "MB" is a small lie that ends
// up in a support conversation about why two tools disagree.
func TestHumanBytesLabelsBinaryUnitsAsBinary(t *testing.T) {
	for _, c := range []struct {
		in   int64
		want string
	}{
		{512, "512 B"},
		{1024, "1.0 KiB"},
		{1536, "1.5 KiB"},
		{1 << 20, "1.0 MiB"},
		{3 << 30, "3.0 GiB"},
	} {
		if got := humanBytes(c.in); got != c.want {
			t.Errorf("humanBytes(%d) = %q, want %q", c.in, got, c.want)
		}
	}
}

// The listener's timeouts are security-relevant, and both were deletable with the
// whole suite still green — the read timeout is the only thing stopping a client
// from holding a handler open by dribbling out a body, and nothing noticed its
// absence. Asserting the values is crude; it is also the difference between a
// guard and a comment.
func TestHTTPServerHasReadTimeouts(t *testing.T) {
	srv := newHTTPServer(":0", http.NotFoundHandler())

	if srv.ReadHeaderTimeout <= 0 {
		t.Error("SECURITY: no ReadHeaderTimeout; slow headers can hold a connection open")
	}
	if srv.ReadTimeout <= 0 {
		t.Error("SECURITY: no ReadTimeout; a dribbled body can hold a handler open indefinitely")
	}
	if srv.ReadTimeout < srv.ReadHeaderTimeout {
		t.Errorf("ReadTimeout (%s) is shorter than ReadHeaderTimeout (%s), so the body gets no time at all",
			srv.ReadTimeout, srv.ReadHeaderTimeout)
	}
	// Deliberately absent: WebSocket streams are long-lived and a write deadline
	// would cut them off. Asserted so that adding one is a decision, not a reflex.
	if srv.WriteTimeout != 0 {
		t.Errorf("WriteTimeout is set (%s); this would break WebSocket streams", srv.WriteTimeout)
	}
}

// TestBuildTLSConfigPreservesACMEALPNProtocol is the regression for a P1 a
// code review caught before merge: buildTLSConfig used to construct a
// hand-rolled tls.Config{GetCertificate: mgr.GetCertificate} instead of
// starting from mgr.TLSConfig(), silently dropping NextProtos — which
// tls-alpn-01 (this app's only ACME challenge path) requires, per
// GetCertificate's own doc comment. That would have broken ACME issuance
// and renewal for every existing install using -acme-domains, not just the
// new embedded proxy feature.
func TestBuildTLSConfigPreservesACMEALPNProtocol(t *testing.T) {
	mgr := &autocert.Manager{
		Prompt:     autocert.AcceptTOS,
		Cache:      autocert.DirCache(t.TempDir()),
		HostPolicy: autocert.HostWhitelist("admin.example.com"),
	}
	tlsConfig := buildTLSConfig(mgr, false)
	if tlsConfig == nil {
		t.Fatal("ACME mode must produce a non-nil tls.Config")
	}
	found := false
	for _, p := range tlsConfig.NextProtos {
		if p == acme.ALPNProto {
			found = true
		}
	}
	if !found {
		t.Errorf("NextProtos = %v, must include %q or tls-alpn-01 (this app's only ACME challenge path) cannot complete",
			tlsConfig.NextProtos, acme.ALPNProto)
	}
	if tlsConfig.GetCertificate == nil {
		t.Error("GetCertificate must be set in ACME mode")
	}
	if tlsConfig.MinVersion != tls.VersionTLS12 {
		t.Errorf("MinVersion = %v, want TLS 1.2", tlsConfig.MinVersion)
	}
}

func TestBuildTLSConfigStaticCertMode(t *testing.T) {
	tlsConfig := buildTLSConfig(nil, true)
	if tlsConfig == nil {
		t.Fatal("static cert/key mode must produce a non-nil tls.Config")
	}
	if tlsConfig.MinVersion != tls.VersionTLS12 {
		t.Errorf("MinVersion = %v, want TLS 1.2", tlsConfig.MinVersion)
	}
}

func TestBuildTLSConfigPlainHTTP(t *testing.T) {
	if tlsConfig := buildTLSConfig(nil, false); tlsConfig != nil {
		t.Errorf("plain HTTP mode must produce a nil tls.Config, got %+v", tlsConfig)
	}
}

// …and that the listener main actually runs is the one the constructor builds.
//
// The test above pins newHTTPServer. It does not pin that anything USES it: a
// literal &http.Server{} written back into run() keeps every test green, which is
// precisely how the timeouts came to be missing in the first place. So this reads
// the package's own source and refuses a second http.Server literal.
//
// Crude, and worth it — the alternative is a guard that only guards a function
// nobody is obliged to call. It catches the realistic regression (a literal written
// back into run() or startPProf, including behind a build tag or inside a closure);
// it does not catch deliberate evasion via new(http.Server), a var declaration or an
// import alias, which are not shapes anyone reaches for by accident.
func TestNoHandRolledHTTPServerInMain(t *testing.T) {
	// parser.ParseDir is deprecated for not honouring build tags. Here that is the
	// point: it reads reexec_windows.go from Linux too, so a literal hidden behind a
	// build tag is still caught.
	fset := token.NewFileSet()
	pkgs, err := parser.ParseDir(fset, ".", nil, 0) //nolint:staticcheck // see above
	if err != nil {
		t.Fatal(err)
	}
	// A test that inspects nothing passes. Counting the one literal we DO expect is
	// what stops this from silently becoming a no-op if the files move, the parse
	// yields nothing, or run() ends up in another package.
	found := 0
	for _, pkg := range pkgs {
		for path, file := range pkg.Files {
			if strings.HasSuffix(path, "_test.go") {
				continue
			}
			ast.Inspect(file, func(n ast.Node) bool {
				lit, ok := n.(*ast.CompositeLit)
				if !ok {
					return true
				}
				sel, ok := lit.Type.(*ast.SelectorExpr)
				if !ok || sel.Sel.Name != "Server" {
					return true
				}
				if ident, ok := sel.X.(*ast.Ident); !ok || ident.Name != "http" {
					return true
				}
				// The one inside newHTTPServer is the point; anything else is a
				// listener built without the timeouts.
				if fn := enclosingFunc(file, lit.Pos()); fn != "newHTTPServer" {
					t.Errorf("%s builds an http.Server by hand in %s; use newHTTPServer so it gets the read timeouts",
						fset.Position(lit.Pos()), fn)
				} else {
					found++
				}
				return true
			})
		}
	}
	if found == 0 {
		t.Fatal("no http.Server literal found at all; this test inspected nothing and would pass whatever main did")
	}
}

// enclosingFunc names the function a position falls inside, or "" at file scope.
func enclosingFunc(file *ast.File, pos token.Pos) string {
	name := ""
	ast.Inspect(file, func(n ast.Node) bool {
		fn, ok := n.(*ast.FuncDecl)
		if ok && fn.Pos() <= pos && pos <= fn.End() {
			name = fn.Name.Name
		}
		return true
	})
	return name
}

// --make-certs writes into --data-dir when it is given, not into the default
// data dir: on a packaged install the default under sudo is root's own config
// dir, where the service never looks.
func TestMakeCertsHonoursDataDir(t *testing.T) {
	want := t.TempDir()
	t.Setenv("DC_DATA_DIR", t.TempDir()) // the place it must NOT go
	withArgs([]string{"--make-certs", "example.lan", "--data-dir", want}, func() {
		_, hosts := wantsMakeCerts()
		if err := makeCerts(hosts); err != nil {
			t.Fatal(err)
		}
	})
	for _, f := range []string{"cert.pem", "key.pem"} {
		if _, err := os.Stat(filepath.Join(want, "tls", f)); err != nil {
			t.Errorf("%s was not written under --data-dir: %v", f, err)
		}
	}
}

// The hints make-certs prints are meant to be pasted into a (root) shell, and the
// paths in them come from --data-dir. Each must reach the shell as one literal
// word, whatever it contains.
func TestMakeCertsHintsQuotePaths(t *testing.T) {
	for _, dir := range []string{
		"/var/lib/dc data",
		"/tmp/it's",
		"/tmp/x; touch /tmp/pwned",
		"/tmp/$(id)`id`",
		"-rf",
	} {
		out, err := exec.Command("sh", "-c", "printf %s "+shQuote(dir)).Output()
		if err != nil {
			t.Fatalf("%q: %v", dir, err)
		}
		if string(out) != dir {
			t.Errorf("%q reached the shell as %q", dir, out)
		}
		if want := "chown -R dockercmd: -- " + shQuote(dir); chownHint(dir) != want {
			t.Errorf("chownHint(%q) = %q, want %q", dir, chownHint(dir), want)
		}
	}
}

// -log-file sends the log to the file; a file that can't be opened stops the
// start instead of leaving the log nowhere.
func TestUseLogFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "dockercmd.log")
	restore, err := useLogFile(path)
	if err != nil {
		t.Fatal(err)
	}
	log.Print("hello from the test")
	restore()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), "hello from the test") {
		t.Errorf("log line not in the file: %q", b)
	}

	if _, err := useLogFile(filepath.Join(t.TempDir(), "missing", "dir", "x.log")); err == nil {
		t.Error("an unopenable log file was accepted; the log would go nowhere")
	}
	if restore, err := useLogFile(""); err != nil {
		t.Errorf("no -log-file: %v", err)
	} else {
		restore()
	}
}

// A restore that crashed mid-swap leaves RESTORE-IN-PROGRESS behind; the
// server must refuse to start on that data dir and say where the old
// installation went, not open (and create) an empty database.
func TestServerRefusesToStartAfterAnInterruptedRestore(t *testing.T) {
	oldArgs, oldFS := os.Args, flag.CommandLine
	defer func() { os.Args, flag.CommandLine = oldArgs, oldFS }()
	flag.CommandLine = flag.NewFlagSet("dockercmd", flag.ContinueOnError)
	os.Args = []string{"dockercmd"}
	dir := t.TempDir()
	t.Setenv("DC_DATA_DIR", dir)
	cfgFile := filepath.Join(t.TempDir(), "empty.env") // not the user's real config
	if err := os.WriteFile(cfgFile, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DC_CONFIG", cfgFile)
	t.Setenv("DC_PORT", "0")
	aside := filepath.Join(dir, "pre-restore-x")
	if err := os.WriteFile(filepath.Join(dir, backup.RestoreMarker), []byte(aside+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	done := make(chan error, 1)
	go func() { done <- runServer(ctx) }()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), aside) {
			t.Fatalf("want a refusal naming %s, got %v", aside, err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the server did not refuse to start")
	}
	if _, err := os.Stat(filepath.Join(dir, "docker-commander.db")); err == nil {
		t.Error("a database was created in the half-restored data dir")
	}
}

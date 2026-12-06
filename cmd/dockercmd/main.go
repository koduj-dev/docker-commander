// Command dockercmd is the Docker Commander server: a single binary that
// monitors and controls Docker containers and serves the embedded web UI.
package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/crypto/acme/autocert"
	"golang.org/x/term"

	"github.com/koduj-dev/docker-commander/internal/acme"
	"github.com/koduj-dev/docker-commander/internal/api"
	"github.com/koduj-dev/docker-commander/internal/auth"
	"github.com/koduj-dev/docker-commander/internal/backup"
	"github.com/koduj-dev/docker-commander/internal/backupjobs"
	"github.com/koduj-dev/docker-commander/internal/config"
	"github.com/koduj-dev/docker-commander/internal/crypto"
	"github.com/koduj-dev/docker-commander/internal/docker"
	"github.com/koduj-dev/docker-commander/internal/history"
	"github.com/koduj-dev/docker-commander/internal/monitor"
	"github.com/koduj-dev/docker-commander/internal/proxy"
	"github.com/koduj-dev/docker-commander/internal/selfupdate"
	"github.com/koduj-dev/docker-commander/internal/service"
	"github.com/koduj-dev/docker-commander/internal/store"
	"github.com/koduj-dev/docker-commander/internal/tlscert"
	"github.com/koduj-dev/docker-commander/internal/ws"
	"github.com/koduj-dev/docker-commander/web"
)

// version is set at build time via -ldflags "-X main.version=…"; "dev" otherwise.
var version = "dev"

func main() {
	if err := run(); err != nil {
		log.Fatalf("fatal: %v", err)
	}
}

// wantsSelfUpgrade reports whether the user invoked the standalone
// `--self-upgrade` action (intercepted before the server config flags parse),
// and whether `--check` was passed (report only, don't install).
func wantsSelfUpgrade() (yes, checkOnly bool) {
	for _, a := range os.Args[1:] {
		if a == "--" {
			break
		}
		switch a {
		case "-self-upgrade", "--self-upgrade":
			yes = true
		case "-check", "--check":
			checkOnly = true
		}
	}
	return yes, checkOnly
}

// elevateAndRerunFn is elevateAndRerun behind a variable so tests can stub it —
// the real one either replaces this process (Unix) or exits it (Windows),
// neither of which a test can survive.
var elevateAndRerunFn = elevateAndRerun

// runSelfUpgrade drives `--self-upgrade`. When the install would fail because
// the executable's directory isn't writable and a terminal is attached, it
// offers to re-exec elevated (sudo / Windows UAC) rather than just printing
// the permission error — the check-only path never reaches this, since
// selfupdate.Run only installs (and so only preflight-checks) when checkOnly
// is false.
func runSelfUpgrade(checkOnly bool) error {
	err := selfupdate.Run(context.Background(), version, os.Stdout, checkOnly)
	var notWritable *selfupdate.ErrNotWritable
	if !errors.As(err, &notWritable) || !term.IsTerminal(int(os.Stdin.Fd())) {
		return err
	}
	if !confirmElevate(err, os.Stdout, os.Stdin) {
		return err
	}
	return elevateAndRerunFn()
}

// confirmElevate prints cause and a y/N prompt to out, and reports whether the
// reply from in agreed to re-exec elevated. Split out from runSelfUpgrade so
// the prompt-parsing logic is testable without a real terminal.
func confirmElevate(cause error, out io.Writer, in io.Reader) bool {
	fmt.Fprintf(out, "%v\nRe-run elevated now? [y/N] ", cause)
	line, err := bufio.NewReader(in).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return false
	}
	answer := strings.ToLower(strings.TrimSpace(line))
	return answer == "y" || answer == "yes"
}

// serviceAction reports the standalone service-management action the user asked
// for (install/uninstall/status), or "" to start the server normally. Like
// `--self-upgrade`, these run instead of the server.
func serviceAction() string {
	for _, a := range os.Args[1:] {
		if a == "--" {
			break
		}
		switch a {
		case "-install-service", "--install-service":
			return "install"
		case "-uninstall-service", "--uninstall-service":
			return "uninstall"
		case "-service-status", "--service-status":
			return "status"
		}
	}
	return ""
}

// backupAction reports a --backup/--restore request: the action, the file it
// names, and whether --passphrase was given. Like the other standalone actions it
// runs instead of the server, so it is parsed before the flag set.
//
// --passphrase takes no value on the command line: the passphrase is read from
// the terminal (or stdin when piped), so it never lands in shell history or in
// the process list where any local user could read it.
func backupAction() (action, file string, passphrase bool) {
	args := os.Args[1:]
	for i, a := range args {
		if a == "--" {
			break
		}
		switch a {
		case "-backup", "--backup":
			action = "backup"
		case "-restore", "--restore":
			action = "restore"
		case "-passphrase", "--passphrase":
			passphrase = true
			continue
		default:
			continue
		}
		if i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
			file = args[i+1]
		}
	}
	return action, file, passphrase
}

// wantsVersion reports whether the user asked for the version and exit, via
// `--version`, `-version`, or a bare `version` subcommand. Like the other
// standalone actions it's handled before the flag set parses.
func wantsVersion() bool {
	for _, a := range os.Args[1:] {
		if a == "--" {
			break
		}
		if a == "-version" || a == "--version" || a == "version" {
			return true
		}
	}
	return false
}

// wantsMakeCerts reports whether the user asked to generate a self-signed TLS
// cert, and any extra hostnames/IPs to add to the certificate's SAN list (the
// non-flag args following `--make-certs`).
func wantsMakeCerts() (yes bool, hosts []string) {
	args := os.Args[1:]
	for i, a := range args {
		if a == "--" {
			break
		}
		if a == "-make-certs" || a == "--make-certs" {
			yes = true
			for _, h := range args[i+1:] {
				if h == "--" || strings.HasPrefix(h, "-") {
					break
				}
				hosts = append(hosts, h)
			}
			break
		}
	}
	return yes, hosts
}

// makeCerts generates a self-signed cert + key into <data-dir>/tls and prints
// how to serve HTTPS with it.
//
// The data dir is --data-dir when given, else the usual resolution. Like
// --backup, this path never reads the config file, so without honouring the
// flag `sudo dockercmd --make-certs` on a packaged install wrote into root's own
// config dir instead of /var/lib/dockercmd.
func makeCerts(hosts []string) error {
	certPEM, keyPEM, err := tlscert.GenerateSelfSigned(hosts)
	if err != nil {
		return err
	}
	dataDir := flagValue("-data-dir", "--data-dir")
	if dataDir == "" {
		dataDir = config.ResolveDataDir()
	}
	dir := filepath.Join(dataDir, "tls")
	certPath, keyPath, err := tlscert.WriteCertPair(dir, certPEM, keyPEM)
	if err != nil {
		return err
	}
	covered := append([]string{"localhost", "127.0.0.1", "::1"}, hosts...)
	fmt.Printf("Wrote a self-signed certificate (valid ~13 months) covering %s:\n", strings.Join(covered, ", "))
	fmt.Printf("  cert: %s\n  key:  %s  (mode 0600)\n\n", certPath, keyPath)
	fmt.Printf("Serve HTTPS with it:\n  DC_TLS_CERT=%s DC_TLS_KEY=%s dockercmd\n", shQuote(certPath), shQuote(keyPath))
	fmt.Println("  (or the -tls-cert / -tls-key flags). It's self-signed, so clients warn until they trust it.")
	if os.Geteuid() == 0 {
		// The key is written 0600 and owned by root; a service running as its own
		// user can't read it until it owns the files.
		fmt.Printf("\nWritten as root. If the server runs as another user (the packaged service runs as dockercmd):\n  %s\n", chownHint(dir))
	}
	return nil
}

// chownHint is the command that hands the data dir to the packaged service's
// user. dir comes from --data-dir, so it is quoted: the line is meant to be
// copied into a root shell.
func chownHint(dir string) string {
	return "chown -R dockercmd: -- " + shQuote(dir)
}

// shQuote single-quotes s for a POSIX shell.
func shQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// runBackupAction performs --backup / --restore and exits. Both need the data dir
// from the normal config resolution, so the config is loaded but the server is
// never started.
func runBackupAction(action, file string, wantPassphrase bool) error {
	if file == "" {
		return fmt.Errorf("--%s needs a file path", action)
	}
	// Resolve the data dir WITHOUT config.Load(): that parses the server flag set,
	// which doesn't know --backup/--restore and would reject them. Same approach
	// as --make-certs. --data-dir is read by hand so it still works here.
	dataDir := flagValue("-data-dir", "--data-dir")
	if dataDir == "" {
		dataDir = config.ResolveDataDir()
	}
	var passphrase string
	var err error
	if wantPassphrase {
		if passphrase, err = readPassphrase(action == "backup"); err != nil {
			return err
		}
	}

	switch action {
	case "backup":
		rep, err := backupDataDir(dataDir, file, passphrase)
		if err != nil {
			return err
		}
		fmt.Printf("backup written to %s (%s uncompressed)\n", file, humanBytes(rep.Bytes))
		// Named, not silently dropped: a symlink's contents were never in the
		// archive — Walk does not follow links — so an operator who pointed
		// projects/ at another disk has a backup that omits it. Saying so at the
		// moment the backup is taken is the only time it is cheap to learn.
		if len(rep.SkippedLinks) > 0 {
			fmt.Println("NOTE: these paths are symbolic links. They are NOT part of this backup, and")
			fmt.Println("      neither is anything they point at — back those up yourself:")
			for _, l := range rep.SkippedLinks {
				fmt.Printf("        %s\n", l)
			}
		}
		if len(rep.ChangedFiles) > 0 {
			fmt.Println("NOTE: these files changed while they were read (a running container writing")
			fmt.Println("      to them?). Each is stored as it was when reading began, which may not")
			fmt.Println("      be a consistent copy:")
			for _, f := range rep.ChangedFiles {
				fmt.Printf("        %s\n", f)
			}
		}
		if passphrase == "" {
			fmt.Println("WARNING: this archive is NOT encrypted and contains the encryption key alongside")
			fmt.Println("         every stored secret (host TLS keys, SMTP and LDAP passwords, registry")
			fmt.Println("         credentials). Treat it exactly like those secrets, or re-run with --passphrase.")
		}
		return nil
	case "restore":
		force := hasFlag("-force", "--force")
		rep, err := backup.RestoreWithReport(file, dataDir, passphrase, force)
		if err != nil {
			if rep != nil && rep.MovedAside != "" {
				fmt.Printf("The previous installation (what could not be put back) is in %s.\n", rep.MovedAside)
			}
			return err
		}
		fmt.Printf("restored %s into %s\n", file, dataDir)
		if rep.MovedAside != "" {
			fmt.Printf("The replaced database and project folders were moved to %s.\n", rep.MovedAside)
			fmt.Println("Delete that folder once the restored installation works.")
		}
		fmt.Println("Start the server to use it.")
		return nil
	}
	return fmt.Errorf("unknown action %q", action)
}

// storeBackuper adapts the store to backup.SQLiteBackuper (which is
// context-free, so the package doesn't depend on the store).
type storeBackuper struct{ st *store.Store }

func (b storeBackuper) BackupTo(path string) error {
	return b.st.BackupTo(context.Background(), path)
}

// backupDataDir snapshots dataDir into file. The database is opened read-only
// through a live connection, so the WAL is accounted for and the server can keep
// running. A data dir with no Docker Commander database is refused rather than
// backed up as an empty one: like --reset-password, this path never reads the
// config file, so `sudo dockercmd --backup` on a packaged install lands in
// root's own config dir unless --data-dir says otherwise.
func backupDataDir(dataDir, file, passphrase string) (*backup.Report, error) {
	db := filepath.Join(dataDir, "docker-commander.db")
	st, err := store.OpenSnapshotSource(db)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil, fmt.Errorf("no database at %s — point at the right one with --data-dir "+
			"(a packaged install uses /var/lib/dockercmd)", db)
	case err != nil:
		return nil, fmt.Errorf("cannot back up %s: %w", db, err)
	}
	defer st.Close()
	return backup.Create(dataDir, file, storeBackuper{st}, passphrase)
}

// flagValue returns the value following one of the given flag names, supporting
// both "--name value" and "--name=value".
func flagValue(names ...string) string {
	args := os.Args[1:]
	for i, a := range args {
		if a == "--" {
			break
		}
		for _, n := range names {
			if a == n && i+1 < len(args) {
				return args[i+1]
			}
			if strings.HasPrefix(a, n+"=") {
				return strings.TrimPrefix(a, n+"=")
			}
		}
	}
	return ""
}

// hasFlag reports whether a bare flag was passed.
func hasFlag(names ...string) bool {
	for _, a := range os.Args[1:] {
		if a == "--" {
			break
		}
		for _, n := range names {
			if a == n {
				return true
			}
		}
	}
	return false
}

// readPassphrase obtains the backup passphrase without ever putting it on the
// command line, where it would land in shell history and in /proc/<pid>/cmdline
// for any local user to read.
//
// On a terminal it prompts with echo off (and asks twice when creating a backup).
// When stdin is a pipe or file it reads one line instead — otherwise scheduled
// backups could not be encrypted at all, which is the case that matters most.
func readPassphrase(confirm bool) (string, error) {
	fd := int(os.Stdin.Fd())
	if !term.IsTerminal(fd) {
		line, err := bufio.NewReader(os.Stdin).ReadString('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			return "", fmt.Errorf("could not read the passphrase from stdin: %w", err)
		}
		pass := strings.TrimRight(line, "\r\n")
		if pass == "" {
			return "", errors.New("empty passphrase on stdin")
		}
		return pass, nil
	}

	fmt.Print("Passphrase: ")
	first, err := term.ReadPassword(fd)
	fmt.Println()
	if err != nil {
		return "", fmt.Errorf("could not read the passphrase: %w", err)
	}
	if len(first) == 0 {
		return "", errors.New("empty passphrase")
	}
	if confirm {
		fmt.Print("Repeat: ")
		again, err := term.ReadPassword(fd)
		fmt.Println()
		if err != nil {
			return "", err
		}
		if string(again) != string(first) {
			return "", errors.New("the passphrases do not match")
		}
	}
	return string(first), nil
}

// usage prints the full help. The standalone actions (--version, --self-upgrade,
// the --*-service trio) are intercepted before the flag set parses, so they
// aren't flags and won't show up in flag.PrintDefaults() — they're listed here
// by hand. Set as flag.Usage so `-h`/`--help` print this and exit 0.
func usage() {
	out := flag.CommandLine.Output()
	fmt.Fprintf(out, `Docker Commander %s — monitor and control Docker from one self-contained binary.

Usage:
  dockercmd [options]          start the server (default)
  dockercmd <action>           run a standalone action and exit

Standalone actions:
  --version, version           print the version and exit
  --make-certs [host…]         write a self-signed TLS cert + key for HTTPS
  --self-upgrade [--check]     upgrade to the latest GitHub release (--check only reports)
  --backup <file>              write a full backup of the data dir (add --passphrase to encrypt)
  --restore <file>             restore a backup into the data dir (server must be stopped)
  --reset-password <user>      set a new password from this machine when it is lost
  --install-service            install as a systemd (Linux) / launchd (macOS) / SCM (Windows) service
  --uninstall-service          remove the service
  --service-status             show the service status

Options:
`, version)
	flag.PrintDefaults()
	fmt.Fprint(out, `
Most options also have a DC_* environment variable and config-file key; see
docs/deployment.md, or `+"`man dockercmd`"+` after --install-service.
`)
}

func run() error {
	// -h/--help prints the full help (with the standalone actions) on stdout.
	flag.CommandLine.SetOutput(os.Stdout)
	flag.Usage = usage

	// Standalone CLI actions run instead of starting the server.
	if wantsVersion() {
		fmt.Printf("dockercmd %s\n", version)
		return nil
	}
	if mk, hosts := wantsMakeCerts(); mk {
		return makeCerts(hosts)
	}
	if up, checkOnly := wantsSelfUpgrade(); up {
		return runSelfUpgrade(checkOnly)
	}
	switch serviceAction() {
	case "install":
		return service.Install(os.Stdout)
	case "uninstall":
		return service.Uninstall(os.Stdout)
	case "status":
		return service.Status(os.Stdout)
	}
	if wantsResetPassword() {
		// Offline, against the data directory, instead of starting the server. The
		// data dir is read by hand for the same reason --backup does it: config.Load
		// parses the server flag set, which does not know this flag.
		dataDir := flagValue("-data-dir", "--data-dir")
		if dataDir == "" {
			dataDir = config.ResolveDataDir()
		}
		return runResetPassword(dataDir, resetPasswordUser())
	}
	if act, file, wantPass := backupAction(); act != "" {
		return runBackupAction(act, file, wantPass)
	}

	// On Windows, the Service Control Manager launches dockercmd with no
	// interactive console and expects the SCM start/stop protocol instead of
	// OS signals (which it never sends) — service.IsWindowsService() detects
	// that and service.RunWindowsService hands control to it. Everywhere else
	// this is always false and falls through to the normal signal-driven path.
	if service.IsWindowsService() {
		return service.RunWindowsService(runServer)
	}

	shutdownCtx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return runServer(shutdownCtx)
}

// useLogFile sends the standard logger to path (-log-file), and returns what
// restores and closes it. An empty path changes nothing. Asked for explicitly,
// so a file that can't be opened stops the start rather than letting the server
// run on with its log going nowhere anyone looks.
func useLogFile(path string) (func(), error) {
	if path == "" {
		return func() {}, nil
	}
	lf, err := service.OpenLogFile(path)
	if err != nil {
		return nil, fmt.Errorf("open log file: %w", err)
	}
	prev := log.Writer()
	log.SetOutput(lf)
	return func() {
		log.SetOutput(prev)
		_ = lf.Close()
	}, nil
}

// runServer loads config, opens the store and serves the API + embedded UI
// until shutdownCtx is cancelled. shutdownCtx comes from an OS signal in the
// normal/systemd/launchd path, or from the Windows SCM's Stop/Shutdown request
// when running as a native Windows service (see service.RunWindowsService).
func runServer(shutdownCtx context.Context) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	cfg.Version = version // expose the build version to the API/UI
	// A restore that crashed mid-swap leaves no database (or half of one) in
	// place: refuse to start, and say how to finish or undo it.
	if err := backup.CheckInterruptedRestore(cfg.DataDir); err != nil {
		return err
	}

	closeLog, err := useLogFile(cfg.LogFile)
	if err != nil {
		return err
	}
	defer closeLog()
	for _, w := range cfg.Warnings {
		log.Printf("warning: %s", w)
	}

	st, err := store.Open(cfg.DBPath())
	if err != nil {
		return err
	}
	defer st.Close()

	ctx := context.Background()
	if err := st.EnsureLocalHost(ctx); err != nil {
		return err
	}
	migrated, err := st.MigrateStrayLocalHosts(ctx, os.Getenv("DOCKER_TLS_VERIFY") != "" || os.Getenv("DOCKER_CERT_PATH") != "")
	if err != nil {
		return fmt.Errorf("migrate stray local hosts: %w", err)
	}
	for _, m := range migrated {
		log.Printf("hosts: %s", m)
	}
	if warns, err := st.LocalHostWarnings(ctx); err == nil {
		for _, w := range warns {
			log.Printf("hosts: %s", w)
		}
	}

	secret, err := loadOrCreateJWTSecret(ctx, st)
	if err != nil {
		return err
	}

	// Encryption key for secrets at rest (registry credentials).
	encKey, err := loadOrCreateSecret(ctx, st, "registry_enc_key")
	if err != nil {
		return err
	}
	cipher, err := crypto.New(encKey)
	if err != nil {
		return err
	}
	st.SetCipher(cipher)
	// Migrate any host TLS private key still stored in plaintext (pre-1.5 rows).
	if err := st.EncryptPlaintextHostKeys(ctx); err != nil {
		log.Printf("warning: could not encrypt existing host keys: %v", err)
	}

	tokens := auth.NewTokenManager(secret, cfg.SessionTTL)
	authSvc := auth.NewService(st, tokens)
	mw := auth.NewMiddleware(tokens, st)

	dm := docker.NewManager(st)
	defer dm.Close()
	hub := ws.NewHub(dm)

	// Metrics history store (Redis if configured, else in-memory).
	hist := history.Open(shutdownCtx, history.Config{
		RedisAddr:     cfg.RedisAddr,
		RedisPassword: cfg.RedisPassword,
		RedisDB:       cfg.RedisDB,
		Retention:     cfg.MetricsRetention,
	})
	defer hist.Close()

	// Start the alerting engine in the background.
	mon := monitor.New(st, dm, hist)
	mon.SetStatsInterval(cfg.MetricsInterval)
	go mon.Run(shutdownCtx)

	// Clear any volume-browser helper containers left over from a previous run.
	go dm.ReapAllVolumeHelpers(shutdownCtx)

	// Start the volume backup job scheduler in the background.
	go backupjobs.Run(shutdownCtx, st, dm)

	// Serve the embedded SPA unless running in dev mode (Vite serves the UI).
	webFS := serveWebFS(cfg)

	srv := api.NewServer(cfg, st, authSvc, mw, dm, hub, mon, hist, webFS)

	// In-app restart: the API "restart" endpoint signals this channel, which
	// gracefully stops the server so run() can re-exec the (just-updated) binary.
	// Only wired where re-exec is possible (not on Windows).
	restartReq := make(chan struct{}, 1)
	var reexec atomic.Bool
	if restartSupported {
		srv.OnRestart(func() {
			select {
			case restartReq <- struct{}{}:
			default:
			}
		})
	}

	// Apply a newer release automatically once an admin opts in (off by default).
	go srv.StartSelfUpdatePolicyLoop(shutdownCtx)

	// Check every project's running services for a newer image at the registry.
	go srv.StartImageUpdatePollLoop(shutdownCtx)

	// Purge history older than the retention policy (alert feed, audit log, project revisions) once a day.
	go srv.StartRetentionLoop(shutdownCtx)

	handler := srv.Handler()
	tlsEnabled := cfg.TLSEnabled()
	acmeMode := len(cfg.ACMEDomains) > 0
	var mgr *autocert.Manager
	if acmeMode {
		mgr = acme.NewManager(cfg.ACMEDomains, cfg.ACMEEmail, cfg.ACMECacheDir, cfg.ACMEDirectoryURL)
	}
	tlsConfig := buildTLSConfig(mgr, tlsEnabled)
	// The embedded per-container reverse proxy (domain_mappings, phase 2):
	// off by default, and only reachable at all when DC's own admin domain is
	// ALSO in ACME mode — the shared-listener design this builds on assumes
	// DC's own admin TLS already exists via autocert on this same listener.
	if cfg.ProxyEnabled && acmeMode {
		px := proxy.New(st, dm, proxy.Config{ACMEEmail: cfg.ACMEEmail, CacheDir: cfg.ProxyACMECacheDir, DirectoryURL: cfg.ACMEDirectoryURL})
		tlsConfig.GetCertificate = proxy.CombinedGetCertificate(mgr, px.ACMEManager(), cfg.ACMEDomains)
		handler = proxy.CombinedHandler(handler, cfg.ACMEDomains, px)
	}
	// (logStartup below reports the resolved on/off/no-op state.)
	httpServer := newHTTPServer(cfg.Addr, handler)
	httpServer.TLSConfig = tlsConfig

	go func() {
		select {
		case <-shutdownCtx.Done():
		case <-restartReq:
			reexec.Store(true)
			log.Println("restart requested (applying update)...")
		}
		log.Println("shutting down...")
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = httpServer.Shutdown(ctx)
	}()

	if cfg.PProf {
		startPProf(shutdownCtx)
	}

	logStartup(cfg)
	serve := httpServer.ListenAndServe
	if acmeMode {
		// Empty paths: httpServer.TLSConfig.GetCertificate (set above —
		// mgr.GetCertificate directly, or proxy.CombinedGetCertificate
		// wrapping it when the proxy is also enabled) supplies certificates
		// dynamically instead of a static file pair.
		serve = func() error { return httpServer.ListenAndServeTLS("", "") }
	} else if tlsEnabled {
		// Cert/key paths are passed to ServeTLS; the http.Server reads them.
		serve = func() error { return httpServer.ListenAndServeTLS(cfg.TLSCert, cfg.TLSKey) }
	}
	if err := serve(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	// An in-app restart was requested: re-exec the on-disk binary in place. All
	// open fds (DB, docker socket) carry O_CLOEXEC, so exec releases them for the
	// new process; reexecSelf only returns on failure.
	if reexec.Load() {
		log.Println("re-executing updated binary...")
		return reexecSelf()
	}
	return nil
}

// humanBytes renders a size the way an operator reads one. Base 1024, labelled
// as such — the rest of the project quotes MiB/GiB and a "MB" that means 2^20
// is the sort of small lie that turns into a support question.
func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for n/div >= unit && exp < 3 {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGT"[exp])
}

// loadOrCreateJWTSecret returns a persistent signing secret, generating one on
// first run. Keeping it stable means sessions survive restarts.
func loadOrCreateJWTSecret(ctx context.Context, st *store.Store) ([]byte, error) {
	return loadOrCreateSecret(ctx, st, "jwt_secret")
}

// loadOrCreateSecret returns a persistent 32-byte secret stored under key in
// the settings table, generating one on first run.
func loadOrCreateSecret(ctx context.Context, st *store.Store, key string) ([]byte, error) {
	existing, err := st.Setting(ctx, key)
	if err != nil {
		return nil, err
	}
	if existing != "" {
		return base64.StdEncoding.DecodeString(existing)
	}
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return nil, err
	}
	if err := st.SetSetting(ctx, key, base64.StdEncoding.EncodeToString(buf)); err != nil {
		return nil, err
	}
	return buf, nil
}

// buildTLSConfig assembles the *tls.Config httpServer will serve with, for
// every TLS mode: ACME (mgr non-nil), static cert/key (tlsEnabled, mgr nil),
// or plain HTTP (neither, returns nil).
//
// Split out from runServer so the ACME branch's own load-bearing property —
// mgr.TLSConfig() (NOT a hand-built tls.Config{GetCertificate: mgr.GetCertificate})
// — has a regression test that doesn't require standing up the whole server.
// mgr.TLSConfig() also sets NextProtos to ["h2", "http/1.1", acme.ALPNProto];
// dropping that (as a hand-built config with only GetCertificate set would)
// silently breaks tls-alpn-01, this app's only ACME challenge path (see
// internal/acme's doc comment) — GetCertificate's own doc says as much:
// "If GetCertificate is used directly, instead of via Manager.TLSConfig,
// package users will also have to add acme.ALPNProto to NextProtos." Only
// .GetCertificate itself is ever swapped afterward (for the embedded
// reverse proxy's combined dispatcher, see runServer) — NextProtos is
// always left exactly as autocert set it.
func buildTLSConfig(mgr *autocert.Manager, tlsEnabled bool) *tls.Config {
	if mgr != nil {
		tlsConfig := mgr.TLSConfig()
		tlsConfig.MinVersion = tls.VersionTLS12
		return tlsConfig
	}
	if tlsEnabled {
		return &tls.Config{MinVersion: tls.VersionTLS12}
	}
	return nil
}

// newHTTPServer builds the public listener.
//
// A function rather than a literal in main so the timeouts can be asserted: they
// are security-relevant and were previously deletable with every test still green.
func newHTTPServer(addr string, h http.Handler) *http.Server {
	return &http.Server{
		Addr:    addr,
		Handler: h,
		// Headers, then the body. Without the second a client can send its headers
		// and dribble out the body forever, holding a handler open — Go runs the
		// handler from the moment the headers land.
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       60 * time.Second,
		// No WriteTimeout: WebSocket streams are long-lived.
		//
		// Routes that legitimately stream for minutes — image load and import, build
		// context, container and volume uploads, project import — replace the read
		// deadline with a rolling one that measures silence instead of duration; see
		// api.streamingBody. Hijacked connections are off this clock entirely:
		// net/http clears deadlines on hijack.
		//
		// Side effect worth knowing: Server.idleTimeout() falls back to ReadTimeout
		// when IdleTimeout is unset, so an idle keep-alive connection now closes
		// after 60s where it previously stayed open. Harmless — the client reconnects
		// — but it is a change, not an accident.
	}
}

// startPProf serves the profiling endpoints on a dedicated loopback-only
// listener (DC_PPROF=1). Binding to 127.0.0.1 — rather than gating by client IP
// on the main router — is what makes it safe: the main router sits behind chi's
// RealIP middleware, whose r.RemoteAddr is spoofable via X-Forwarded-For, so a
// separate physically-loopback listener is the only reliable boundary. It is
// never reachable off-box; capture profiles through an SSH tunnel.
func startPProf(ctx context.Context) {
	const addr = "127.0.0.1:6060"
	// Same timeouts as the public listener. Loopback-only and opt-in, so the risk is
	// small — but nothing here streams, and "it is only reachable locally" is a
	// reason to bound it cheaply rather than a reason to skip it.
	srv := newHTTPServer(addr, api.PProfHandler())
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = srv.Shutdown(sctx)
	}()
	go func() {
		log.Printf("pprof: profiling on http://%s/debug/pprof/ (loopback only — tunnel in via SSH)", addr)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Printf("pprof: listener error: %v", err)
		}
	}()
}

func serveWebFS(cfg config.Config) fs.FS {
	if cfg.Dev {
		return nil // Vite dev server hosts the UI on its own port
	}
	dist, err := web.DistFS()
	if err != nil {
		log.Printf("warning: embedded web assets unavailable: %v", err)
		return nil
	}
	return dist
}

func logStartup(cfg config.Config) {
	scheme := "http"
	if cfg.TLSEnabled() {
		scheme = "https"
	}
	log.Printf("Docker Commander %s listening on %s://%s", version, scheme, cfg.Addr)
	if len(cfg.ACMEDomains) > 0 {
		log.Printf("TLS: automatic via ACME for %s (cache: %s)", strings.Join(cfg.ACMEDomains, ", "), cfg.ACMECacheDir)
	}
	if cfg.ConfigFile != "" {
		log.Printf("config file: %s", cfg.ConfigFile)
	} else {
		log.Printf("config file: none (flags/env only)")
	}
	log.Printf("data dir: %s", cfg.DataDir)
	if cfg.MCPEnabled {
		oauth := "bearer tokens only (set DC_MCP_PUBLIC_URL to enable OAuth)"
		if cfg.MCPPublicURL != "" {
			oauth = "bearer tokens + OAuth (" + cfg.MCPPublicURL + ")"
		}
		log.Printf("MCP server: ENABLED at %s://%s/mcp — auth: %s", scheme, cfg.Addr, oauth)
	} else {
		log.Printf("MCP server: disabled (set DC_MCP_ENABLED=1 to enable)")
	}
	if cfg.ProxyEnabled && len(cfg.ACMEDomains) > 0 {
		log.Printf("embedded reverse proxy: ENABLED for local-host projects' domain_mappings (cert cache: %s)", cfg.ProxyACMECacheDir)
	} else if cfg.ProxyEnabled {
		log.Printf("embedded reverse proxy: requested but NOT started (requires ACME mode — set -acme-domains/DC_ACME_DOMAINS)")
	} else {
		log.Printf("embedded reverse proxy: disabled (set DC_PROXY_ENABLED=1 to enable)")
	}
	if cfg.Dev {
		log.Printf("dev mode: serving API only; run the Vite dev server for the UI")
	}
}

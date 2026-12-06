package docker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/moby/moby/client"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
	"golang.org/x/crypto/ssh/knownhosts"

	"github.com/koduj-dev/docker-commander/internal/store"
)

// remoteDockerSocket is where the daemon listens on the remote host.
const remoteDockerSocket = "/var/run/docker.sock"

// HostKeyUnknownError is returned on first contact with an SSH host whose key
// is neither pinned in the DB nor present in ~/.ssh/known_hosts. The caller can
// surface the fingerprint to the operator and, on explicit approval, pin it.
type HostKeyUnknownError struct {
	Fingerprint string // SHA256:… of the presented key
	KeyType     string // e.g. "ssh-ed25519"
}

func (e *HostKeyUnknownError) Error() string {
	return fmt.Sprintf("host key not trusted (%s %s) — verify and trust it before connecting", e.KeyType, e.Fingerprint)
}

// HostKeyMismatchError is returned when the presented key differs from the one
// we already trust. This is a hard stop: it can mean a reinstalled host — or a
// man-in-the-middle. We never auto-accept; the operator must re-trust manually.
type HostKeyMismatchError struct {
	Fingerprint string // SHA256:… of the key actually presented now
}

func (e *HostKeyMismatchError) Error() string {
	return fmt.Sprintf("REMOTE HOST KEY CHANGED — presented %s does not match the trusted key. "+
		"This may indicate a man-in-the-middle attack. Re-trust the host only if you changed it deliberately", e.Fingerprint)
}

// buildSSHClient connects a Docker client over SSH. The host's Address is
// "user@host[:port]". Authentication uses the server's own SSH agent and/or
// default private keys — no key material is stored in the app. The Docker API
// then talks to the remote unix socket tunnelled through the SSH connection.
//
// The returned io.Closer owns the SSH connection. client.Client.Close only
// closes idle HTTP connections, so without it every evicted client left its SSH
// connection — socket, mux goroutines, a remote sshd session — open for good
// (#387). Closing it retires the tunnel: the SSH connection goes away once the
// last request still using it (a log stream, say) has finished.
func buildSSHClient(h *store.Host) (*client.Client, io.Closer, error) {
	sshConn, err := dialSSH(h)
	if err != nil {
		return nil, nil, err
	}
	tun := &sshTunnel{c: sshConn}

	// Custom transport: every HTTP request the Docker client makes is dialled
	// to the remote daemon socket over the SSH connection. No Proxy is set, so a
	// HTTP(S)_PROXY in the environment can't hijack the tunnelled requests.
	httpClient := &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return tun.dial(ctx, "unix", remoteDockerSocket)
			},
			// A request still running when the client is retired hands its
			// connection back to the idle pool afterwards, past the
			// CloseIdleConnections of client.Close. Without a timeout an idle
			// connection is kept for ever, and with it the retired tunnel.
			IdleConnTimeout: 90 * time.Second,
		},
	}

	// Option order is load-bearing: client.WithHost runs sockets.ConfigureTransport,
	// which OVERWRITES the transport's DialContext with a default TCP dialer. So
	// WithHTTPClient must come LAST, ensuring our SSH-tunnelling transport (with
	// its DialContext) is the one that survives — otherwise the client tries to
	// resolve the "docker.ssh" placeholder over DNS and fails.
	c, err := client.New(
		client.WithHost("tcp://docker.ssh:2375"), // placeholder; our DialContext ignores the address
		client.WithHTTPClient(httpClient),
	)
	if err != nil {
		_ = sshConn.Close()
		return nil, nil, err
	}
	return c, tun, nil
}

// sshConnCloser is what sshTunnel needs from an *ssh.Client; an interface so
// the retire-then-drain bookkeeping can be tested without an SSH server.
type sshConnCloser interface {
	Dial(network, addr string) (net.Conn, error)
	Close() error
}

// sshTunnel counts the connections opened through an SSH client so that
// retiring it (Close) closes the SSH connection only once nothing uses it.
//
// "Nothing uses it" includes a grace period. Retiring happens when the manager
// evicts the client (a failed Ping, a host edit), but code mid-way through a
// multi-step operation may still hold the old *client.Client and make its next
// call a moment later. Before tunnels were closed at all, that call simply
// redialled through the still-open SSH connection; closing at the instant the
// last stream ended would turn it into a net.ErrClosed. So the SSH connection
// is closed only after it has been idle for sshTunnelGrace since retirement —
// any dial in between cancels the countdown. Simpler and sturdier than
// tracking the *client.Client's own lifetime (finalizers), and still bounded.
type sshTunnel struct {
	c       sshConnCloser
	mu      sync.Mutex
	open    int
	retired bool
	closed  bool
	timer   *time.Timer
}

// sshTunnelGrace is how long a retired, idle tunnel stays open. A var so tests
// can shorten it.
var sshTunnelGrace = 2 * time.Minute

// sshChannelOpenTimeout bounds opening a channel to the remote socket. The
// handshake deadline does not cover it: a peer that stays connected but stops
// answering channel opens (a frozen host, a wedged sshd) held every dial — and
// with it the tunnel's use count, so a retired tunnel never went idle. A var so
// tests can shorten it.
var sshChannelOpenTimeout = 20 * time.Second

// errChannelOpenTimeout is returned when the peer did not answer in time; the
// SSH connection is then closed, as one that stopped answering is presumed dead.
var errChannelOpenTimeout = errors.New("ssh: the remote host did not answer opening a connection to the Docker socket in time; the SSH connection was closed")

type dialResult struct {
	conn net.Conn
	err  error
}

func (t *sshTunnel) dial(ctx context.Context, network, addr string) (net.Conn, error) {
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		return nil, net.ErrClosed
	}
	if t.timer != nil {
		t.timer.Stop() // in use again; closeIfIdle also re-checks open
		t.timer = nil
	}
	t.open++
	t.mu.Unlock()

	// ssh.Client.Dial takes no context, so it runs on its own and this waits
	// for whichever comes first: the answer, the caller giving up, or the
	// channel-open bound.
	done := make(chan dialResult, 1)
	go func() {
		conn, err := t.c.Dial(network, addr)
		done <- dialResult{conn, err}
	}()
	stuck := time.NewTimer(sshChannelOpenTimeout)
	select {
	case r := <-done:
		stuck.Stop()
		if r.err != nil {
			t.release()
			return nil, r.err
		}
		return &tunnelConn{Conn: r.conn, t: t}, nil
	case <-stuck.C:
		t.breakConn()
		if r := <-done; r.conn != nil { // the close makes the pending open return
			_ = r.conn.Close()
		}
		t.release()
		return nil, errChannelOpenTimeout
	case <-ctx.Done():
		// The caller gave up (a cancelled request, its own deadline). That
		// alone says nothing about the connection, so it stays; the open
		// finishes in the background — still under the bound — and gives its
		// use back.
		go func() {
			select {
			case r := <-done:
				stuck.Stop()
				if r.conn != nil {
					_ = r.conn.Close()
				}
			case <-stuck.C:
				t.breakConn()
				if r := <-done; r.conn != nil {
					_ = r.conn.Close()
				}
			}
			t.release()
		}()
		return nil, ctx.Err()
	}
}

// breakConn closes an SSH connection that stopped answering. Every dial
// waiting on it returns, later dials fail at once, and the manager's health
// check replaces the client.
func (t *sshTunnel) breakConn() {
	t.mu.Lock()
	already := t.closed
	t.closed = true
	if t.timer != nil {
		t.timer.Stop()
		t.timer = nil
	}
	t.mu.Unlock()
	if !already {
		_ = t.c.Close()
	}
}

func (t *sshTunnel) release() {
	t.mu.Lock()
	t.open--
	t.scheduleCloseLocked()
	t.mu.Unlock()
}

// Close retires the tunnel: the SSH connection is closed once it has been idle
// for sshTunnelGrace.
func (t *sshTunnel) Close() error {
	t.mu.Lock()
	t.retired = true
	t.scheduleCloseLocked()
	t.mu.Unlock()
	return nil
}

func (t *sshTunnel) scheduleCloseLocked() {
	if t.retired && t.open == 0 && !t.closed && t.timer == nil {
		t.timer = time.AfterFunc(sshTunnelGrace, t.closeIfIdle)
	}
}

func (t *sshTunnel) closeIfIdle() {
	t.mu.Lock()
	if t.closed || t.open > 0 {
		t.mu.Unlock()
		return
	}
	t.closed = true
	t.timer = nil
	t.mu.Unlock()
	_ = t.c.Close()
}

type tunnelConn struct {
	net.Conn
	t    *sshTunnel
	once sync.Once
}

func (c *tunnelConn) Close() error {
	err := c.Conn.Close()
	c.once.Do(c.t.release)
	return err
}

// sshHandshakeTimeout bounds the whole SSH handshake (banner, key exchange,
// authentication). ssh.ClientConfig.Timeout covers only the TCP connect, so a
// peer that accepts and then stalls — sshd MaxStartups throttling, a host
// frozen under load, a tarpit — held the handshake for ever (#386). A var so
// tests can shorten it.
var sshHandshakeTimeout = 20 * time.Second

// sshDialHandshake is ssh.Dial with the handshake bounded by
// sshHandshakeTimeout as well as the TCP connect by cfg.Timeout.
func sshDialHandshake(addr string, cfg *ssh.ClientConfig) (*ssh.Client, error) {
	conn, err := net.DialTimeout("tcp", addr, cfg.Timeout)
	if err != nil {
		return nil, err
	}
	_ = conn.SetDeadline(time.Now().Add(sshHandshakeTimeout))
	c, chans, reqs, err := ssh.NewClientConn(conn, addr, cfg)
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	_ = conn.SetDeadline(time.Time{}) // the connection is long-lived from here on
	return ssh.NewClient(c, chans, reqs), nil
}

// dialSSH opens an SSH connection to the host, enforcing our host-key trust
// policy. It is shared by the Docker client transport and the port prober.
func dialSSH(h *store.Host) (*ssh.Client, error) {
	user, addr, err := parseSSHAddress(h.Address)
	if err != nil {
		return nil, err
	}
	auth, closeAgent := sshAuthMethods()
	// The agent is only needed to sign during authentication; its connection
	// used to stay open until GC finalised it, one fd per dial (#387).
	defer closeAgent()
	if len(auth) == 0 {
		return nil, fmt.Errorf("ssh: no auth available (start an ssh-agent or add a key under ~/.ssh)")
	}

	// Capture the host-key verification error explicitly: ssh.Dial wraps the
	// callback error in an opaque "handshake failed" string, so we stash the
	// typed error in a closure and return it verbatim below.
	var hostKeyErr error
	cfg := &ssh.ClientConfig{
		User: user,
		Auth: auth,
		HostKeyCallback: func(hostname string, _ net.Addr, key ssh.PublicKey) error {
			if err := verifyHostKey(h, hostname, key); err != nil {
				hostKeyErr = err
				return err
			}
			return nil
		},
		Timeout: 10 * time.Second,
	}

	sshConn, err := sshDialHandshake(addr, cfg)
	if err != nil {
		if hostKeyErr != nil {
			return nil, hostKeyErr
		}
		return nil, fmt.Errorf("ssh dial %s: %w", addr, err)
	}
	return sshConn, nil
}

// parseSSHAddress splits "user@host[:port]" into (user, "host:port").
func parseSSHAddress(s string) (user, hostPort string, err error) {
	s = strings.TrimPrefix(s, "ssh://")
	at := strings.LastIndex(s, "@")
	if at < 0 {
		return "", "", fmt.Errorf("ssh address must be user@host[:port]")
	}
	user = s[:at]
	host := s[at+1:]
	if user == "" || host == "" {
		return "", "", fmt.Errorf("ssh address must be user@host[:port]")
	}
	if !strings.Contains(host, ":") {
		host += ":22"
	}
	return user, host, nil
}

// verifyHostKey enforces our trust policy for the daemon's SSH host key:
//
//  1. If a key is pinned for this host (DB), the presented key must match it
//     exactly; otherwise it is a HostKeyMismatchError (possible MITM).
//  2. Otherwise fall back to ~/.ssh/known_hosts: a match is trusted, a recorded
//     host with a different key is a mismatch.
//  3. Otherwise the host is unknown — HostKeyUnknownError, so the operator can
//     review the fingerprint and explicitly trust it.
//
// This replaces the previous InsecureIgnoreHostKey, which trusted any key.
func verifyHostKey(h *store.Host, hostname string, key ssh.PublicKey) error {
	if h.HostKey != "" {
		pinned, _, _, _, err := ssh.ParseAuthorizedKey([]byte(h.HostKey))
		if err == nil && keysEqual(pinned, key) {
			return nil
		}
		return &HostKeyMismatchError{Fingerprint: ssh.FingerprintSHA256(key)}
	}

	if cb := knownHostsCallback(); cb != nil {
		// hostname is the host:port ssh.Dial handshook against; passing it lets
		// the knownhosts callback actually find a matching known_hosts entry
		// (an empty hostname never matches any recorded line). The callback
		// also requires remote.String() to itself parse as host:port — it
		// splits that *before* even looking at hostname — so an empty
		// net.IPAddr{} fails immediately regardless of hostname; hostAddr
		// below satisfies that with the same host:port.
		err := cb(hostname, hostAddr(hostname), key)
		if err == nil {
			return nil
		}
		var ke *knownhosts.KeyError
		if errors.As(err, &ke) && len(ke.Want) > 0 {
			// The host is recorded under some name with a different key.
			return &HostKeyMismatchError{Fingerprint: ssh.FingerprintSHA256(key)}
		}
		// ke.Want empty → simply not recorded; fall through to "unknown".
	}

	return &HostKeyUnknownError{Fingerprint: ssh.FingerprintSHA256(key), KeyType: key.Type()}
}

// hostAddr adapts a "host:port" string to net.Addr, which is all the
// knownhosts callback needs from it (it calls .String()).
type hostAddr string

func (a hostAddr) Network() string { return "tcp" }
func (a hostAddr) String() string  { return string(a) }

// knownHostsCallback returns a callback backed by ~/.ssh/known_hosts, or nil if
// the file is absent/unreadable (in which case only DB-pinned keys are trusted).
func knownHostsCallback() ssh.HostKeyCallback {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil
	}
	path := filepath.Join(home, ".ssh", "known_hosts")
	if _, err := os.Stat(path); err != nil {
		return nil
	}
	cb, err := knownhosts.New(path)
	if err != nil {
		log.Printf("ssh: cannot read %s: %v", path, err)
		return nil
	}
	return cb
}

// keysEqual reports whether two SSH public keys are byte-for-byte identical.
func keysEqual(a, b ssh.PublicKey) bool {
	if a == nil || b == nil {
		return false
	}
	am, bm := a.Marshal(), b.Marshal()
	if len(am) != len(bm) {
		return false
	}
	for i := range am {
		if am[i] != bm[i] {
			return false
		}
	}
	return true
}

// errHostKeyCaptured ends a host-key probe as soon as the key is in hand.
var errHostKeyCaptured = errors.New("host key captured")

// probeSSHHostKey connects far enough to capture the daemon's presented host
// key, accepting whatever is offered. It backs the explicit "trust" action:
// the caller pins the returned key after the operator approves the fingerprint.
//
// The key arrives during key exchange, before authentication, and the probe
// stops right there: the callback rejects the connection once it has the key.
// A server whose key nobody has approved yet must not be offered our
// credentials. Authenticating used to follow, which told an unverified server
// every public key in the agent and the default key files.
func probeSSHHostKey(h *store.Host) (keyLine, fingerprint string, err error) {
	user, addr, err := parseSSHAddress(h.Address)
	if err != nil {
		return "", "", err
	}

	var captured ssh.PublicKey
	cfg := &ssh.ClientConfig{
		User: user, // no Auth: the handshake ends before authentication
		HostKeyCallback: func(_ string, _ net.Addr, key ssh.PublicKey) error {
			captured = key
			return errHostKeyCaptured
		},
		Timeout: 10 * time.Second,
	}

	conn, dialErr := sshDialHandshake(addr, cfg)
	if conn != nil {
		_ = conn.Close()
	}
	if captured == nil {
		// Never got to key exchange — a real connectivity/timeout failure.
		if dialErr != nil {
			return "", "", fmt.Errorf("ssh dial %s: %w", addr, dialErr)
		}
		return "", "", fmt.Errorf("ssh: no host key presented by %s", addr)
	}
	line := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(captured)))
	return line, ssh.FingerprintSHA256(captured), nil
}

// sshAuthMethods gathers auth from the ssh-agent and default key files. The
// returned func closes the agent connection; call it once the handshake is
// over.
func sshAuthMethods() ([]ssh.AuthMethod, func()) {
	var methods []ssh.AuthMethod
	closeAgent := func() {}

	if sock := os.Getenv("SSH_AUTH_SOCK"); sock != "" {
		if conn, err := net.Dial("unix", sock); err == nil {
			methods = append(methods, ssh.PublicKeysCallback(agent.NewClient(conn).Signers))
			closeAgent = func() { _ = conn.Close() }
		}
	}

	home, err := os.UserHomeDir()
	if err == nil {
		var signers []ssh.Signer
		for _, name := range []string{"id_ed25519", "id_rsa", "id_ecdsa"} {
			data, err := os.ReadFile(filepath.Join(home, ".ssh", name))
			if err != nil {
				continue
			}
			if signer, err := ssh.ParsePrivateKey(data); err == nil {
				signers = append(signers, signer)
			} else {
				log.Printf("ssh: skipping %s (passphrase-protected keys are not supported): %v", name, err)
			}
		}
		if len(signers) > 0 {
			methods = append(methods, ssh.PublicKeys(signers...))
		}
	}
	return methods, closeAgent
}

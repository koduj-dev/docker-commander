// Package docker manages connections to one or more Docker engines and exposes
// a domain-shaped API (containers, networks, stats, logs) for the rest of the
// app. Connections are created lazily per host and cached.
package docker

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net/http"
	"sync"

	"github.com/moby/moby/client"
	"golang.org/x/crypto/ssh"

	"github.com/koduj-dev/docker-commander/internal/store"
)

// Manager owns Docker client connections keyed by host ID.
type Manager struct {
	store *store.Store

	mu sync.Mutex
	// clients holds the Docker API client per host; sshConns holds a separate
	// SSH connection per ssh-host, used by the port prober to tunnel TCP probes
	// to ports on the remote host.
	clients  map[int64]*client.Client
	sshConns map[int64]*ssh.Client

	// diskCache holds the expensive `system df -v` report per host (see DiskReport).
	diskCache *diskReportCache

	// newClient builds the Docker client for a host. Swappable so the connection
	// bookkeeping — caching, eviction, and not holding the lock across a dial —
	// can be tested without a daemon or an SSH server. Production always uses
	// buildClient.
	newClient func(*store.Host) (*client.Client, error)
}

// NewManager returns a manager that resolves hosts from the store.
func NewManager(s *store.Store) *Manager {
	return &Manager{
		store:     s,
		clients:   make(map[int64]*client.Client),
		sshConns:  make(map[int64]*ssh.Client),
		diskCache: newDiskReportCache(),
		newClient: buildClient,
	}
}

// Client returns a connected Docker client for the given host ID, creating and
// caching it on first use. A hostID <= 0 means "the default local host", which
// lets clients (REST and WebSocket) omit the host when targeting localhost.
func (m *Manager) Client(ctx context.Context, hostID int64) (*client.Client, error) {
	if hostID <= 0 {
		id, err := m.defaultHostID(ctx)
		if err != nil {
			return nil, err
		}
		hostID = id
	}
	recordHost(ctx, hostID)

	m.mu.Lock()
	if c, ok := m.clients[hostID]; ok {
		m.mu.Unlock()
		return c, nil
	}
	m.mu.Unlock()

	// Built OUTSIDE the lock. For an ssh host buildClient dials synchronously,
	// and ssh.Dial's handshake is not bounded by ctx — so holding the
	// manager-wide mutex across it stalls every other host, including the local
	// one, for as long as one unreachable peer takes to fail. The UI freezing in
	// ten-second bursts because a laptop is asleep is not acceptable.
	h, err := m.store.HostByID(ctx, hostID)
	if err != nil {
		return nil, err
	}
	c, err := m.newClient(h)
	if err != nil {
		return nil, err
	}

	// Two callers can race here; keep the first one cached so a single client is
	// shared, and close the loser rather than leaking its connection.
	m.mu.Lock()
	defer m.mu.Unlock()
	if existing, ok := m.clients[hostID]; ok {
		_ = c.Close()
		return existing, nil
	}
	m.clients[hostID] = c
	return c, nil
}

// ErrNoLocalHost is returned for host 0 when the store has no local host row
// (an admin deleted it; it is recreated on the next start).
var ErrNoLocalHost = errors.New("no local Docker host is configured (it was removed; restart Docker Commander to recreate it, or pick a host)")

// defaultHostID returns the local host's ID — host 0 means the local daemon and
// nothing else.
//
// It used to fall back to the first host row when no local row existed. But
// host 0 is in every scope: RBAC (Grant.HasHost) and MCP token narrowing both
// treat it as "local, always allowed". So after an admin deleted the local row,
// any caller scoped to one host could reach whichever remote host happened to be
// first just by omitting the host (GHSA-9cp3-6qrv-wpvq). Failing is the only
// answer that keeps "0 is local" true for every check that relies on it.
//
// The same row LocalHostID names (lowest id), so every component agrees on
// which row host 0 is even if an old database holds a stray second local row.
func (m *Manager) defaultHostID(ctx context.Context) (int64, error) {
	id, err := m.store.LocalHostID(ctx)
	if errors.Is(err, store.ErrNotFound) {
		return 0, ErrNoLocalHost
	}
	return id, err
}

// ProbeHostKey connects to an SSH host and returns its presented public key
// (authorized_keys line) and SHA256 fingerprint, trusting whatever is offered.
// It is used only by the explicit trust flow, so the operator can pin a key
// after reviewing its fingerprint.
func (m *Manager) ProbeHostKey(ctx context.Context, hostID int64) (keyLine, fingerprint string, err error) {
	h, err := m.store.HostByID(ctx, hostID)
	if err != nil {
		return "", "", err
	}
	if h.Kind != "ssh" {
		return "", "", errors.New("host key trust applies to ssh hosts only")
	}
	return probeSSHHostKey(h)
}

// Disconnect drops the cached client for a host (e.g. after it is deleted or
// reconfigured), so the next use reconnects with fresh settings.
func (m *Manager) Disconnect(hostID int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if c, ok := m.clients[hostID]; ok {
		_ = c.Close()
		delete(m.clients, hostID)
	}
	if c, ok := m.sshConns[hostID]; ok {
		_ = c.Close()
		delete(m.sshConns, hostID)
	}
}

// Close disconnects all cached clients.
func (m *Manager) Close() {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, c := range m.clients {
		_ = c.Close()
	}
	for _, c := range m.sshConns {
		_ = c.Close()
	}
	m.clients = make(map[int64]*client.Client)
	m.sshConns = make(map[int64]*ssh.Client)
}

// buildClient constructs a Docker client appropriate for the host kind.
func buildClient(h *store.Host) (*client.Client, error) {
	// API-version negotiation is the SDK's default, so no option for it.
	var opts []client.Opt

	switch h.Kind {
	case "local", "":
		// FromEnv honours DOCKER_HOST/DOCKER_CERT_PATH and otherwise falls
		// back to the OS default socket (unix socket / windows named pipe).
		//
		// A local row's Address is deliberately ignored. Host 0 and the
		// local row are in every scope, so an address here would let whoever
		// wrote the row point everyone's unnamed-host requests at their own
		// daemon (GHSA-9cp3-6qrv-wpvq). Only the operator's own environment
		// decides where "local" is. Extra old local rows with an address are
		// converted to tcp hosts at startup (store.MigrateStrayLocalHosts).
		opts = append(opts, client.FromEnv)

	case "tcp":
		if h.Address == "" {
			return nil, errors.New("tcp host requires an address")
		}
		opts = append(opts, client.WithHost(h.Address))
		if h.TLSCA != "" || h.TLSCert != "" {
			httpClient, err := tlsHTTPClient(h)
			if err != nil {
				return nil, err
			}
			opts = append(opts, client.WithHTTPClient(httpClient))
		}

	case "ssh":
		return buildSSHClient(h)

	default:
		return nil, fmt.Errorf("unknown host kind %q", h.Kind)
	}

	return client.New(opts...)
}

// tlsHTTPClient builds an *http.Client trusting the host CA and presenting the
// client certificate, all from PEM material stored in the DB (no temp files).
func tlsHTTPClient(h *store.Host) (*http.Client, error) {
	cfg := &tls.Config{MinVersion: tls.VersionTLS12}

	if h.TLSCA != "" {
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM([]byte(h.TLSCA)) {
			return nil, errors.New("invalid TLS CA PEM")
		}
		cfg.RootCAs = pool
	}
	if h.TLSCert != "" && h.TLSKey != "" {
		cert, err := tls.X509KeyPair([]byte(h.TLSCert), []byte(h.TLSKey))
		if err != nil {
			return nil, fmt.Errorf("invalid TLS client keypair: %w", err)
		}
		cfg.Certificates = []tls.Certificate{cert}
	}

	return &http.Client{Transport: &http.Transport{TLSClientConfig: cfg}}, nil
}

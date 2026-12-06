package store

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"
)

// Host describes a Docker engine endpoint the app can connect to.
//
// Kind is one of:
//   - "local": the local daemon (unix socket / windows named pipe)
//   - "tcp":   a remote daemon over TCP, optionally TLS-secured
//   - "ssh":   a remote daemon reached through an SSH tunnel
type Host struct {
	ID         int64
	Name       string
	Kind       string
	Address    string
	TLSCA      string
	TLSCert    string
	TLSKey     string
	HostKey    string // pinned SSH host public key (authorized_keys line); ssh hosts only
	AlertEmail string // per-host alert recipient override (falls back to global SMTP To)
	Disabled   bool   // when true the monitor ignores this host (no events/stats)
	// Quarantine, when set, says why the host must not be dialled at all; see
	// MigrateStrayLocalHosts. Unlike Disabled it blocks every connection, and
	// enabling the host does not clear it: editing its connection settings to
	// a dialable address (UpdateHost) does, or deleting it.
	Quarantine string
	// QuarantineCode says why, as one of the Quarantine* codes.
	QuarantineCode string
	CreatedAt      time.Time
}

// ListHosts returns all configured hosts ordered by name.
func (s *Store) ListHosts(ctx context.Context) ([]Host, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, name, kind, address, tls_ca, tls_cert, tls_key, host_key, alert_email, disabled, quarantine, quarantine_code, created_at
		FROM hosts ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []Host
	for rows.Next() {
		var h Host
		var created string
		var disabled int
		if err := rows.Scan(&h.ID, &h.Name, &h.Kind, &h.Address, &h.TLSCA, &h.TLSCert, &h.TLSKey, &h.HostKey, &h.AlertEmail, &disabled, &h.Quarantine, &h.QuarantineCode, &created); err != nil {
			return nil, err
		}
		h.Disabled = disabled != 0
		h.CreatedAt, _ = time.Parse(time.RFC3339, created)
		s.decryptHostKey(&h)
		out = append(out, h)
	}
	return out, rows.Err()
}

// HostByID returns a single host or ErrNotFound.
func (s *Store) HostByID(ctx context.Context, id int64) (*Host, error) {
	var h Host
	var created string
	var disabled int
	err := s.db.QueryRowContext(ctx, `
		SELECT id, name, kind, address, tls_ca, tls_cert, tls_key, host_key, alert_email, disabled, quarantine, quarantine_code, created_at
		FROM hosts WHERE id = ?`, id).
		Scan(&h.ID, &h.Name, &h.Kind, &h.Address, &h.TLSCA, &h.TLSCert, &h.TLSKey, &h.HostKey, &h.AlertEmail, &disabled, &h.Quarantine, &h.QuarantineCode, &created)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	h.Disabled = disabled != 0
	h.CreatedAt, _ = time.Parse(time.RFC3339, created)
	s.decryptHostKey(&h)
	return &h, nil
}

// ErrLocalHostReserved refuses creating a second `kind = 'local'` row.
var ErrLocalHostReserved = errors.New("the local host is built in and can't be added; add a tcp or ssh host instead")

// CreateHost inserts a new host and returns its ID. The TLS private key is
// encrypted at rest (CA and client cert are public, so they're stored as-is).
//
// It refuses `kind = 'local'`. A local row is not just another host: host 0
// means "the local row", and every scope check treats host 0 (and the local
// row's id, via NormalizeHostID) as always in reach. So whoever could add a
// local row — with any address, or simply sorting first — decided where every
// request that names no host went, an admin's deploy included
// (GHSA-9cp3-6qrv-wpvq). EnsureLocalHost is the only way a local row is made.
func (s *Store) CreateHost(ctx context.Context, h *Host) (int64, error) {
	if h.Kind == "local" || h.Kind == "" {
		return 0, ErrLocalHostReserved
	}
	return s.insertHost(ctx, h)
}

func (s *Store) insertHost(ctx context.Context, h *Host) (int64, error) {
	key := h.TLSKey
	if key != "" && s.cipher != nil {
		enc, err := s.cipher.Encrypt(key)
		if err != nil {
			return 0, err
		}
		key = enc
	}
	res, err := s.db.ExecContext(ctx, `
		INSERT INTO hosts (name, kind, address, tls_ca, tls_cert, tls_key, alert_email, disabled, quarantine, quarantine_code, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		h.Name, h.Kind, h.Address, h.TLSCA, h.TLSCert, key, h.AlertEmail, boolToInt(h.Disabled), h.Quarantine, h.QuarantineCode,
		time.Now().UTC().Format(time.RFC3339))
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// decryptHostKey decrypts a host's TLS private key in place. It's best-effort:
// a value that isn't ciphertext (a legacy plaintext row) is left untouched, so
// existing hosts keep working until re-encrypted.
func (s *Store) decryptHostKey(h *Host) {
	if h.TLSKey == "" || s.cipher == nil {
		return
	}
	if pk, err := s.cipher.Decrypt(h.TLSKey); err == nil {
		h.TLSKey = pk
	}
}

// EncryptPlaintextHostKeys re-encrypts any host TLS private key still stored in
// plaintext (rows created before encryption-at-rest). Called once at startup,
// after the cipher is set; a no-op when there's nothing to migrate.
func (s *Store) EncryptPlaintextHostKeys(ctx context.Context) error {
	if s.cipher == nil {
		return nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT id, tls_key FROM hosts WHERE tls_key != ''`)
	if err != nil {
		return err
	}
	type row struct {
		id  int64
		key string
	}
	var plaintext []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.id, &r.key); err != nil {
			rows.Close()
			return err
		}
		if _, err := s.cipher.Decrypt(r.key); err != nil {
			plaintext = append(plaintext, r) // not ciphertext → needs encrypting
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, r := range plaintext {
		enc, err := s.cipher.Encrypt(r.key)
		if err != nil {
			return err
		}
		if _, err := s.db.ExecContext(ctx, `UPDATE hosts SET tls_key = ? WHERE id = ?`, enc, r.id); err != nil {
			return err
		}
	}
	return nil
}

// SetHostAlertEmail sets a host's per-host alert recipient override.
func (s *Store) SetHostAlertEmail(ctx context.Context, id int64, email string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE hosts SET alert_email = ? WHERE id = ?`, email, id)
	return err
}

// SetHostDisabled toggles whether the monitor ignores a host.
func (s *Store) SetHostDisabled(ctx context.Context, id int64, disabled bool) error {
	v := 0
	if disabled {
		v = 1
	}
	_, err := s.db.ExecContext(ctx, `UPDATE hosts SET disabled = ? WHERE id = ?`, v, id)
	return err
}

// HostConnection is a tcp host's connection settings.
type HostConnection struct {
	Address, TLSCA, TLSCert, TLSKey string
}

// UsesTLS reports whether a client built from c speaks TLS: it does with a CA
// or a client certificate (see the docker package's buildPlainClient).
func (c HostConnection) UsesTLS() bool { return c.TLSCA != "" || c.TLSCert != "" }

// ConnectionPatch changes some of a tcp host's connection settings; nil fields
// keep their current value.
type ConnectionPatch struct {
	Address, TLSCA, TLSCert, TLSKey *string
}

// HostUpdate is a partial change to a host; nil fields are left as they are.
type HostUpdate struct {
	AlertEmail *string
	Disabled   *bool
	Connection *ConnectionPatch
}

// HostUpdateResult reports what a connection change did: the settings before
// and after (read and written inside the update's transaction) and whether it
// lifted a quarantine.
type HostUpdateResult struct {
	Old, New HostConnection
	Lifted   bool
	// Quarantine is the reason the host is still quarantined after the
	// update, empty when it isn't (or the update lifted it).
	Quarantine string
}

// ErrInvalidConnection refuses connection settings a tcp host can't use. The
// message says why; it is safe to show the caller.
var ErrInvalidConnection = errors.New("invalid connection settings")

// ErrNotTCPHost refuses a connection change to a host that isn't kind tcp: an
// ssh host's pinned key belongs to its address, and the local host never uses
// a stored address.
var ErrNotTCPHost = errors.New("only a tcp host's connection settings can be edited; delete and add an ssh host again")

// ValidateTCPAddress checks an address for a tcp host:
//
//   - unix:///path/to.sock, or
//   - tcp://host:port, optionally with a path (the Docker client uses it as
//     its base path);
//
// with the scheme in lowercase exactly (the client hands it to net.Dial, which
// knows "tcp", not "TCP"), and no user, password, query or fragment: none of
// them mean anything to the Docker client, and credentials would end up in the
// audit log and the host list. http(s):// and an address without a port are
// refused.
func ValidateTCPAddress(addr string) error {
	bad := fmt.Errorf("%w: the address must be unix:///path/to.sock or tcp://host:port", ErrInvalidConnection)
	if !strings.HasPrefix(addr, "tcp://") && !strings.HasPrefix(addr, "unix://") {
		return bad
	}
	if strings.ContainsAny(addr, "?#@") {
		return fmt.Errorf("%w: the address can't carry a user, password, query or fragment", ErrInvalidConnection)
	}
	u, err := url.Parse(addr)
	if err != nil {
		return bad
	}
	switch u.Scheme {
	case "unix":
		if u.Host != "" || !strings.HasPrefix(u.Path, "/") || len(u.Path) < 2 {
			return bad
		}
	case "tcp":
		if u.Hostname() == "" || u.Port() == "" {
			return bad
		}
	default:
		return bad
	}
	return nil
}

// ValidateTLSPair refuses a client certificate without its key or a key
// without its certificate.
func ValidateTLSPair(cert, key string) error {
	if (cert == "") != (key == "") {
		return fmt.Errorf("%w: a client certificate and its key go together; give both or neither", ErrInvalidConnection)
	}
	return nil
}

// ValidateTLSSettings checks a tcp host's TLS settings the way its client will
// use them, so a broken PEM is a clear error now rather than a host that never
// connects: the CA must parse as certificates, the client certificate and key
// must be a matching pair (both or neither), and a unix:// socket takes no TLS
// at all (the TLS transport dials TCP).
func ValidateTLSSettings(addr, ca, cert, key string) error {
	if err := ValidateTLSPair(cert, key); err != nil {
		return err
	}
	if strings.HasPrefix(addr, "unix://") && (ca != "" || cert != "" || key != "") {
		return fmt.Errorf("%w: a unix:// socket is local and takes no TLS settings", ErrInvalidConnection)
	}
	if ca != "" && !x509.NewCertPool().AppendCertsFromPEM([]byte(ca)) {
		return fmt.Errorf("%w: the CA is not a PEM certificate", ErrInvalidConnection)
	}
	if cert != "" {
		if _, err := tls.X509KeyPair([]byte(cert), []byte(key)); err != nil {
			return fmt.Errorf("%w: the client certificate and key are not a valid PEM pair", ErrInvalidConnection)
		}
	}
	return nil
}

// RedactAddress drops any user/password, query and fragment from an address
// before it is shown or logged. Addresses are validated without them now, but
// an older row may hold one, and a query may carry a token
// ("tcp://h:2376?token=…"). It doesn't rely on URL parsing, which fails on
// exactly the odd strings an old row may hold: whatever precedes the last '@'
// of the authority goes, an address with an '@' it can't place is not shown at
// all, and everything from the first '?' or '#' is replaced by the marker
// "?…", so the reader can tell something was left out.
func RedactAddress(addr string) string {
	prefix, rest := "", addr
	if i := strings.Index(addr, "://"); i >= 0 {
		prefix, rest = addr[:i+3], addr[i+3:]
	}
	auth, tail := rest, ""
	if j := strings.IndexAny(rest, "/?#"); j >= 0 {
		auth, tail = rest[:j], rest[j:]
	}
	if k := strings.LastIndex(auth, "@"); k >= 0 {
		auth = auth[k+1:]
	}
	if strings.Contains(tail, "@") {
		return "<redacted>"
	}
	if j := strings.IndexAny(tail, "?#"); j >= 0 {
		tail = tail[:j] + "?…"
	}
	return prefix + auth + tail
}

// liftsQuarantine says whether new connection settings resolve the reason a
// host was quarantined for. The address must be a valid one (ValidateTCPAddress)
// in every case.
//
//   - bad-address: the address could not be dialled; a valid one fixes it.
//   - no-tls: the address was dialable, but the TLS came from the environment.
//     Settings that make the client speak TLS fix it, and so does a unix://
//     socket (local; nothing crosses the network). Re-saving the address or
//     clearing the CA would still dial plain HTTP.
//   - anything else (unknown or empty, e.g. written by hand): TLS, strictly.
func liftsQuarantine(code string, c HostConnection) bool {
	if ValidateTCPAddress(c.Address) != nil {
		return false
	}
	switch code {
	case QuarantineBadAddress:
		return true
	case QuarantineNoTLS:
		return c.UsesTLS() || strings.HasPrefix(c.Address, "unix://")
	default:
		// The certificate/key pairing is already enforced (ValidateTLSSettings).
		return c.UsesTLS()
	}
}

// hostUpdateBetween is a test seam: called inside UpdateHost's transaction after
// the connection settings are written and before the other fields are. nil in
// production.
var hostUpdateBetween func() error

// UpdateHost applies upd in ONE transaction, so a failure part way leaves the
// host as it was rather than repointed but otherwise unchanged. A connection
// patch is merged with the row as read inside that transaction, so two admins
// editing different fields at once don't revert each other.
//
// A connection change must be valid (ValidateTCPAddress for a new address,
// ValidateTLSSettings for the result) and is refused for a host that isn't kind
// tcp. It lifts a quarantine (Host.Quarantine) in the same statement when the
// new settings resolve its reason (see liftsQuarantine). The TLS key is
// encrypted at rest, as in CreateHost.
func (s *Store) UpdateHost(ctx context.Context, id int64, upd HostUpdate) (HostUpdateResult, error) {
	var res HostUpdateResult
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return res, err
	}
	defer func() { _ = tx.Rollback() }()
	var cur Host
	err = tx.QueryRowContext(ctx,
		`SELECT kind, address, tls_ca, tls_cert, tls_key, quarantine, quarantine_code FROM hosts WHERE id = ?`, id).
		Scan(&cur.Kind, &cur.Address, &cur.TLSCA, &cur.TLSCert, &cur.TLSKey, &cur.Quarantine, &cur.QuarantineCode)
	if errors.Is(err, sql.ErrNoRows) {
		return res, ErrNotFound
	}
	if err != nil {
		return res, err
	}
	s.decryptHostKey(&cur)
	res.Quarantine = cur.Quarantine
	if p := upd.Connection; p != nil {
		if cur.Kind != "tcp" {
			return res, ErrNotTCPHost
		}
		res.Old = HostConnection{Address: cur.Address, TLSCA: cur.TLSCA, TLSCert: cur.TLSCert, TLSKey: cur.TLSKey}
		c := res.Old
		for _, f := range []struct{ in, out *string }{{p.Address, &c.Address}, {p.TLSCA, &c.TLSCA}, {p.TLSCert, &c.TLSCert}, {p.TLSKey, &c.TLSKey}} {
			if f.in != nil {
				*f.out = *f.in
			}
		}
		if p.Address != nil {
			if err := ValidateTCPAddress(c.Address); err != nil {
				return res, err
			}
		}
		if err := ValidateTLSSettings(c.Address, c.TLSCA, c.TLSCert, c.TLSKey); err != nil {
			return res, err
		}
		quarantine, code := cur.Quarantine, cur.QuarantineCode
		if quarantine != "" && liftsQuarantine(code, c) {
			quarantine, code, res.Lifted = "", "", true
		}
		res.Quarantine = quarantine
		key := c.TLSKey
		if key != "" && s.cipher != nil {
			if key, err = s.cipher.Encrypt(key); err != nil {
				return res, err
			}
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE hosts SET address = ?, tls_ca = ?, tls_cert = ?, tls_key = ?, quarantine = ?, quarantine_code = ? WHERE id = ?`,
			c.Address, c.TLSCA, c.TLSCert, key, quarantine, code, id); err != nil {
			return res, err
		}
		res.New = c
		if hostUpdateBetween != nil {
			if err := hostUpdateBetween(); err != nil {
				return res, err
			}
		}
	}
	if upd.AlertEmail != nil {
		if _, err := tx.ExecContext(ctx, `UPDATE hosts SET alert_email = ? WHERE id = ?`, *upd.AlertEmail, id); err != nil {
			return res, err
		}
	}
	if upd.Disabled != nil {
		if _, err := tx.ExecContext(ctx, `UPDATE hosts SET disabled = ? WHERE id = ?`, boolToInt(*upd.Disabled), id); err != nil {
			return res, err
		}
	}
	return res, tx.Commit()
}

// DeleteHost removes a host by ID.
func (s *Store) DeleteHost(ctx context.Context, id int64) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM hosts WHERE id = ?`, id)
	return err
}

// SetHostKey pins (or clears, when key is "") the trusted SSH host public key
// for a host. Subsequent connections verify the daemon's key against it.
func (s *Store) SetHostKey(ctx context.Context, id int64, key string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE hosts SET host_key = ? WHERE id = ?`, key, id)
	return err
}

// EnsureLocalHost guarantees a "local" host row exists so the app is usable
// immediately on first run without manual host configuration.
func (s *Store) EnsureLocalHost(ctx context.Context) error {
	var n int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM hosts WHERE kind = 'local'`).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return nil
	}
	_, err := s.insertHost(ctx, &Host{Name: "local", Kind: "local"})
	return err
}

// Quarantine codes (Host.QuarantineCode): why a host was quarantined, so a
// later edit can tell whether it fixes that (see liftsQuarantine).
const (
	QuarantineNoTLS      = "no-tls"
	QuarantineBadAddress = "bad-address"
)

// Quarantine reasons set by MigrateStrayLocalHosts.
const (
	quarantineNoTLS      = "converted from a local host that used the TLS settings in the environment; edit its connection settings to add its CA, certificate and key, or delete it"
	quarantineBadAddress = "converted from a local host whose address is not a unix:// or tcp:// URL; edit its address, or delete it"
)

// MigrateStrayLocalHosts converts the extra `kind = 'local'` rows an older
// database may hold — any local row other than host 0 (the lowest id) that
// carries an address — into ordinary remote hosts. CreateHost used to accept
// such rows and buildClient used to dial their address, so they were a
// rootless/podman socket or another daemon in all but name. Since local rows
// always use the default socket, leaving them alone would silently send their
// projects to a different daemon under the old name.
//
//   - a unix:// or tcp:// address (any case) becomes kind 'tcp' with the same
//     address, its scheme lowercased, as long as it then passes the check a
//     new tcp host does (ValidateTCPAddress: a path is fine; a user,
//     password, query or fragment is not):
//     the daemon it always reached, now as a remote host with its own scope
//     (it no longer counts as the shared local host every user can see);
//   - any other address — credentials in it included: an admin enters the
//     address again rather than a live host keeping them — cannot be dialled as a tcp host, so the row becomes
//     kind 'tcp', disabled AND quarantined (Host.Quarantine): no connection
//     to it is made at all until an admin edits its address (or deletes it);
//   - envTLS says the process environment carries Docker TLS settings
//     (DOCKER_TLS_VERIFY / DOCKER_CERT_PATH). A local row's client took its TLS
//     from there, while a tcp host's TLS comes only from its stored PEMs, so a
//     tcp:// row converted as is would dial the daemon in plain HTTP. With
//     envTLS set, EVERY stray that isn't a unix socket — whatever its address
//     looks like — is disabled and quarantined with the no-tls code instead,
//     for an admin to edit in its certificates (key files are not copied into the database behind their
//     back). Disabled alone would not do: it only stops the monitor, and
//     enabling the host again would dial it in plain HTTP.
//
// Maintenance windows aimed at a stray local row were stored with host 0 (every
// local row normalised to it), so they keep covering the real local daemon and
// no longer cover the converted host. Which ones were meant for it can't be
// told, so when anything is converted every window naming host 0 is listed for
// review.
//
// It returns one line per migrated row or window to review, for the startup
// log. Idempotent.
func (s *Store) MigrateStrayLocalHosts(ctx context.Context, envTLS bool) ([]string, error) {
	primary, err := s.LocalHostID(ctx)
	if errors.Is(err, ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	rows, err := tx.QueryContext(ctx, `SELECT id, name, address FROM hosts WHERE kind = 'local' AND id != ? AND address != '' ORDER BY id`, primary)
	if err != nil {
		return nil, err
	}
	type stray struct {
		id         int64
		name, addr string
	}
	var found []stray
	for rows.Next() {
		var h stray
		if err := rows.Scan(&h.id, &h.name, &h.addr); err != nil {
			rows.Close()
			return nil, err
		}
		found = append(found, h)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var out []string
	for _, h := range found {
		shown := RedactAddress(h.addr) // a legacy address may carry credentials
		// Schemes compare case-insensitively here (url.Parse lowers them):
		// "TCP://h:2376" is the same daemon as "tcp://h:2376".
		// The scheme is lowercased first, then the address must pass the same
		// check a new tcp host does (ValidateTCPAddress): no user, password,
		// query or fragment — a converted host must not keep credentials in
		// its address — and a path after the port is fine.
		addr, dialable := migratedAddress(h.addr)
		unixSocket := dialable && strings.HasPrefix(addr, "unix://")
		if envTLS && !unixSocket {
			// The old local row took its TLS from the environment. Whatever its
			// address looks like, unless it is a local socket, it may have been
			// reached over TLS that a tcp host would not use: quarantine it
			// with the reason that only real TLS (or a socket) clears.
			if _, err := tx.ExecContext(ctx, `UPDATE hosts SET kind = 'tcp', disabled = 1, quarantine = ?, quarantine_code = ? WHERE id = ?`, quarantineNoTLS, QuarantineNoTLS, h.id); err != nil {
				return nil, err
			}
			out = append(out, fmt.Sprintf("host %d (%q) was a local host with address %q, reached with the TLS settings in DOCKER_TLS_VERIFY/DOCKER_CERT_PATH; converted to a tcp host and QUARANTINED so it is never dialled without TLS — edit its connection settings to add its CA, certificate and key, or delete it", h.id, h.name, shown))
			continue
		}
		if dialable {
			if _, err := tx.ExecContext(ctx, `UPDATE hosts SET kind = 'tcp', address = ? WHERE id = ?`, addr, h.id); err != nil {
				return nil, err
			}
			out = append(out, fmt.Sprintf("host %d (%q) was a local host with address %q; converted to a tcp host with that address", h.id, h.name, RedactAddress(addr)))
			continue
		}
		if _, err := tx.ExecContext(ctx, `UPDATE hosts SET kind = 'tcp', disabled = 1, quarantine = ?, quarantine_code = ? WHERE id = ?`, quarantineBadAddress, QuarantineBadAddress, h.id); err != nil {
			return nil, err
		}
		out = append(out, fmt.Sprintf("host %d (%q) was a local host with address %q, which is not a unix:///path or tcp://host:port address without a user, password, query or fragment; converted to a tcp host and QUARANTINED — edit its address, or delete it", h.id, h.name, shown))
	}
	if len(found) > 0 {
		windows, err := maintenanceWindowsOnHost0(ctx, tx)
		if err != nil {
			return nil, err
		}
		for _, w := range windows {
			out = append(out, fmt.Sprintf("maintenance window %d (%q) covers the local host (host 0); a window set up for a converted host was stored that way, so it still silences the local daemon and not the converted host — review it", w.id, w.name))
		}
	}
	return out, tx.Commit()
}

type windowRef struct {
	id   int64
	name string
}

// maintenanceWindowsOnHost0 lists the maintenance windows whose host list names
// host 0. A window with no host list covers every host and is not listed.
func maintenanceWindowsOnHost0(ctx context.Context, tx *sql.Tx) ([]windowRef, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id, name, host_ids FROM maintenance_windows ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []windowRef
	for rows.Next() {
		var w windowRef
		var raw string
		if err := rows.Scan(&w.id, &w.name, &raw); err != nil {
			return nil, err
		}
		if containsInt64(unmarshalIDs(raw), 0) {
			out = append(out, w)
		}
	}
	return out, rows.Err()
}

// migratedAddress lowercases a legacy address's scheme ("TCP://h:2376" is the
// daemon "tcp://h:2376" reaches) and reports whether the result is an address
// a new tcp host would be allowed (ValidateTCPAddress).
func migratedAddress(addr string) (string, bool) {
	i := strings.Index(addr, ":")
	if i <= 0 {
		return addr, false
	}
	norm := strings.ToLower(addr[:i]) + addr[i:]
	return norm, ValidateTCPAddress(norm) == nil
}

// LocalHostWarnings describes local rows that don't look like the one
// EnsureLocalHost creates: more than one, or one with an address. Both could
// only come from an older database (CreateHost refuses local rows now). They
// are harmless — a local row always uses the default socket and host 0 is the
// lowest-id local row — but an operator should know they are there.
func (s *Store) LocalHostWarnings(ctx context.Context) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, name, address FROM hosts WHERE kind = 'local' ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	n := 0
	for rows.Next() {
		var id int64
		var name, addr string
		if err := rows.Scan(&id, &name, &addr); err != nil {
			return nil, err
		}
		n++
		if n > 1 {
			out = append(out, fmt.Sprintf("host %d (%q) is an extra local host; it is the same local daemon as host %s — delete it", id, name, "0"))
		}
		if addr != "" {
			out = append(out, fmt.Sprintf("local host %d (%q) has address %q, which is ignored: a local host always uses the default Docker socket (DOCKER_HOST)", id, name, addr))
		}
	}
	return out, rows.Err()
}

// NormalizeHostID collapses the two ways the local daemon can be named into one.
// A request may say host 0 ("the default local host") or the id of the seeded
// `kind = 'local'` row — they mean the same daemon, and host scoping has to treat
// them the same or the local daemon ends up reachable under one name and not the
// other. Returns 0 for either, and id unchanged for a remote host.
func (s *Store) NormalizeHostID(ctx context.Context, id int64) int64 {
	if id == 0 {
		return 0
	}
	var kind string
	if err := s.db.QueryRowContext(ctx, `SELECT kind FROM hosts WHERE id = ?`, id).Scan(&kind); err != nil {
		return id // unknown host: leave it alone, the caller's scope will deny it
	}
	if kind == "local" {
		return 0
	}
	return id
}

// LocalHostID returns the id of the local daemon's host row.
func (s *Store) LocalHostID(ctx context.Context) (int64, error) {
	var id int64
	err := s.db.QueryRowContext(ctx, `SELECT id FROM hosts WHERE kind = 'local' ORDER BY id LIMIT 1`).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ErrNotFound
	}
	return id, err
}

package store

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

// PENTEST (GHSA-9cp3-6qrv-wpvq): host 0 and the local row are in every scope,
// so a local row can only be the one EnsureLocalHost makes. Anyone who could
// add another — with an address, or just a name that sorts first — decided
// where every unnamed-host request went.
func TestPentestCreateHost_RefusesLocalRows(t *testing.T) {
	s, ctx := newStore(t)
	for _, kind := range []string{"local", ""} {
		if _, err := s.CreateHost(ctx, &Host{Name: "aaa", Kind: kind, Address: "tcp://10.255.255.9:2375"}); !errors.Is(err, ErrLocalHostReserved) {
			t.Errorf("SECURITY: CreateHost(kind=%q) = %v, want ErrLocalHostReserved", kind, err)
		}
	}
	var n int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM hosts`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("refused creates left %d rows (%v)", n, err)
	}
	// EnsureLocalHost still works, exactly once.
	for i := 0; i < 2; i++ {
		if err := s.EnsureLocalHost(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM hosts WHERE kind='local'`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("want exactly one local row, got %d (%v)", n, err)
	}
}

// A stray local row from an older database — named to sort first, with an
// address — must not become host 0, and is reported.
func TestStrayLocalRowDoesNotBecomeHost0(t *testing.T) {
	s, ctx := newStore(t)
	if err := s.EnsureLocalHost(ctx); err != nil {
		t.Fatal(err)
	}
	real, err := s.LocalHostID(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, `INSERT INTO hosts (name, kind, address, created_at) VALUES ('aaa', 'local', 'tcp://10.255.255.9:2375', '2026-01-01T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.LocalHostID(ctx); got != real {
		t.Errorf("SECURITY: the stray local row (sorted first by name) became host 0: %d, want %d", got, real)
	}
	warns, err := s.LocalHostWarnings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(warns, "\n")
	if !strings.Contains(joined, "extra local host") || !strings.Contains(joined, "is ignored") {
		t.Errorf("the stray row should be reported (extra + ignored address), got %q", joined)
	}
}

// Upgrade: an older database could hold a second local row with an address
// (a rootless/podman socket, another daemon). Local rows now always use the
// default socket, so left alone its projects would silently move to another
// daemon under the old name. Startup converts it to the tcp host it really was;
// an address a tcp host cannot dial is disabled instead.
func TestMigrateStrayLocalHosts(t *testing.T) {
	s, ctx := newStore(t)
	if err := s.EnsureLocalHost(ctx); err != nil {
		t.Fatal(err)
	}
	primary, err := s.LocalHostID(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// The primary row with an address keeps its identity (address ignored, warned).
	if _, err := s.db.ExecContext(ctx, `UPDATE hosts SET address = 'unix:///run/user/1000/docker.sock' WHERE id = ?`, primary); err != nil {
		t.Fatal(err)
	}
	insert := func(name, addr string) int64 {
		res, err := s.db.ExecContext(ctx, `INSERT INTO hosts (name, kind, address, created_at) VALUES (?, 'local', ?, '2026-01-01T00:00:00Z')`, name, addr)
		if err != nil {
			t.Fatal(err)
		}
		id, _ := res.LastInsertId()
		return id
	}
	podman := insert("podman", "unix:///run/user/1000/podman/podman.sock")
	remote := insert("box", "tcp://10.0.0.5:2375")
	weird := insert("weird", "ssh://admin@10.0.0.6")
	nopath := insert("relative", "unix://docker.sock")
	empty := insert("empty", "unix://")
	alias := insert("alias", "")

	msgs, err := s.MigrateStrayLocalHosts(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 5 {
		t.Errorf("want 5 migration lines, got %d: %q", len(msgs), msgs)
	}
	check := func(id int64, kind, addr string, disabled bool) {
		t.Helper()
		h, err := s.HostByID(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if h.Kind != kind || h.Address != addr || h.Disabled != disabled {
			t.Errorf("host %d = kind %q addr %q disabled %v; want %q %q %v", id, h.Kind, h.Address, h.Disabled, kind, addr, disabled)
		}
		// A row disabled by the migration can't be dialled as stored, so it is
		// quarantined too; a converted row that works is not.
		if (h.Quarantine != "") != disabled {
			t.Errorf("host %d quarantine = %q; want quarantined=%v", id, h.Quarantine, disabled)
		}
		if kind == "tcp" && s.NormalizeHostID(ctx, id) != id {
			t.Errorf("SECURITY: migrated host %d still normalises to the shared local host", id)
		}
	}
	check(primary, "local", "unix:///run/user/1000/docker.sock", false)
	check(podman, "tcp", "unix:///run/user/1000/podman/podman.sock", false)
	check(remote, "tcp", "tcp://10.0.0.5:2375", false)
	check(weird, "tcp", "ssh://admin@10.0.0.6", true)
	check(nopath, "tcp", "unix://docker.sock", true)
	check(empty, "tcp", "unix://", true)
	check(alias, "local", "", false)

	// Idempotent.
	if again, err := s.MigrateStrayLocalHosts(ctx, false); err != nil || len(again) != 0 {
		t.Errorf("second run = %q, %v; want nothing", again, err)
	}
}

// A stray tcp:// local row took its TLS from DOCKER_TLS_VERIFY/DOCKER_CERT_PATH;
// converted as is it would dial in plain HTTP. With TLS in the environment it
// is converted disabled, with a line asking for the certificates. A unix socket
// has no TLS and converts normally.
func TestMigrateStrayLocalHosts_EnvTLSDisablesTCP(t *testing.T) {
	s, ctx := newStore(t)
	if err := s.EnsureLocalHost(ctx); err != nil {
		t.Fatal(err)
	}
	insert := func(name, addr string) int64 {
		res, err := s.db.ExecContext(ctx, `INSERT INTO hosts (name, kind, address, created_at) VALUES (?, 'local', ?, '2026-01-01T00:00:00Z')`, name, addr)
		if err != nil {
			t.Fatal(err)
		}
		id, _ := res.LastInsertId()
		return id
	}
	tlsRow := insert("tls", "tcp://10.0.0.5:2376")
	sock := insert("podman", "unix:///run/podman/podman.sock")
	msgs, err := s.MigrateStrayLocalHosts(ctx, true)
	if err != nil {
		t.Fatal(err)
	}
	h, _ := s.HostByID(ctx, tlsRow)
	if h.Kind != "tcp" || !h.Disabled || h.Quarantine == "" {
		t.Errorf("SECURITY: tcp:// row with env TLS = kind %q disabled %v quarantine %q; want tcp + disabled + quarantined (it would dial without TLS)", h.Kind, h.Disabled, h.Quarantine)
	}
	if !strings.Contains(strings.Join(msgs, "\n"), "certificate") {
		t.Errorf("the log should ask for the certificates, got %q", msgs)
	}
	if h, _ := s.HostByID(ctx, sock); h.Kind != "tcp" || h.Disabled {
		t.Errorf("unix socket row = kind %q disabled %v; want an enabled tcp host", h.Kind, h.Disabled)
	}

	if h.QuarantineCode != QuarantineNoTLS {
		t.Errorf("quarantine code = %q, want %q", h.QuarantineCode, QuarantineNoTLS)
	}

	// Enabling it again, or changing its alert email, must not lift the
	// quarantine: that would dial the daemon in plain HTTP after all.
	enable, email := false, "ops@example.test"
	if res, err := s.UpdateHost(ctx, tlsRow, HostUpdate{Disabled: &enable, AlertEmail: &email}); err != nil || res.Lifted {
		t.Fatalf("enable + email = %+v, %v", res, err)
	}
	if h, _ := s.HostByID(ctx, tlsRow); h.Quarantine == "" || h.Disabled || h.AlertEmail != email {
		t.Errorf("SECURITY: enable/email edit = %+v; want applied and still quarantined", h)
	}
	if _, err := s.UpdateHost(ctx, 999999, HostUpdate{AlertEmail: &email}); err != ErrNotFound {
		t.Errorf("edit of a missing host = %v, want ErrNotFound", err)
	}
}

func strp(s string) *string { return &s }

// A host quarantined because its TLS came from the environment has a perfectly
// dialable tcp:// address and no TLS of its own. Only settings that make the
// client speak TLS lift it: re-saving the address, clearing the CA or adding
// just a key would still dial plain HTTP. Uses the real migrated row shape.
func TestUpdateHost_NoTLSQuarantineNeedsRealTLS(t *testing.T) {
	s, ctx := newStore(t)
	if err := s.EnsureLocalHost(ctx); err != nil {
		t.Fatal(err)
	}
	res, err := s.db.ExecContext(ctx, `INSERT INTO hosts (name, kind, address, created_at) VALUES ('tls', 'local', 'tcp://10.0.0.5:2376', '2026-01-01T00:00:00Z')`)
	if err != nil {
		t.Fatal(err)
	}
	id, _ := res.LastInsertId()
	if _, err := s.MigrateStrayLocalHosts(ctx, true); err != nil {
		t.Fatal(err)
	}
	if h, _ := s.HostByID(ctx, id); h.Kind != "tcp" || h.TLSCA != "" || h.TLSCert != "" || h.Quarantine == "" {
		t.Fatalf("fixture is not the migrated shape: %+v", h)
	}
	ca, cert, key := testTLS(t)
	for name, p := range map[string]ConnectionPatch{
		"same address": {Address: strp("tcp://10.0.0.5:2376")},
		"empty CA":     {TLSCA: strp("")},
		"new address":  {Address: strp("tcp://10.0.0.7:2376")},
	} {
		r, err := s.UpdateHost(ctx, id, HostUpdate{Connection: &p})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if h, _ := s.HostByID(ctx, id); r.Lifted || h.Quarantine == "" {
			t.Errorf("SECURITY: %s lifted a no-TLS quarantine while the host still dials plain HTTP (%+v)", name, h)
		}
	}
	// A key alone is refused outright (no certificate to go with it).
	if _, err := s.UpdateHost(ctx, id, HostUpdate{Connection: &ConnectionPatch{TLSKey: strp("K")}}); !errors.Is(err, ErrInvalidConnection) {
		t.Errorf("a key without a certificate = %v, want ErrInvalidConnection", err)
	}
	// CA + client certificate + key: TLS, lifted.
	r, err := s.UpdateHost(ctx, id, HostUpdate{Connection: &ConnectionPatch{TLSCA: strp(ca), TLSCert: strp(cert), TLSKey: strp(key)}})
	if err != nil || !r.Lifted {
		t.Fatalf("real TLS settings = %+v, %v; want lifted", r, err)
	}
	if h, _ := s.HostByID(ctx, id); h.Quarantine != "" || h.QuarantineCode != "" || h.TLSKey != key {
		t.Errorf("after lifting: %+v", h)
	}
}

// A host quarantined for an address it can't dial stays quarantined when only
// its TLS settings change; a dialable address lifts it, with or without TLS.
func TestUpdateHost_UndialableAddressKeepsQuarantine(t *testing.T) {
	s, ctx := newStore(t)
	if err := s.EnsureLocalHost(ctx); err != nil {
		t.Fatal(err)
	}
	res, err := s.db.ExecContext(ctx, `INSERT INTO hosts (name, kind, address, created_at) VALUES ('weird', 'local', 'ssh://admin@10.0.0.6', '2026-01-01T00:00:00Z')`)
	if err != nil {
		t.Fatal(err)
	}
	id, _ := res.LastInsertId()
	if _, err := s.MigrateStrayLocalHosts(ctx, false); err != nil {
		t.Fatal(err)
	}
	ca, _, _ := testTLS(t)
	r, err := s.UpdateHost(ctx, id, HostUpdate{Connection: &ConnectionPatch{TLSCA: strp(ca)}})
	if err != nil {
		t.Fatal(err)
	}
	if h, _ := s.HostByID(ctx, id); r.Lifted || h.Quarantine == "" {
		t.Fatalf("SECURITY: a TLS-only edit lifted the quarantine of an undialable host (%+v, %+v)", r, h)
	}
	if r, err := s.UpdateHost(ctx, id, HostUpdate{Connection: &ConnectionPatch{Address: strp("tcp://10.0.0.6:2375")}}); err != nil || !r.Lifted {
		t.Fatalf("a dialable address must lift it: %+v, %v", r, err)
	}
}

// Connection settings a tcp host can't use are refused: credentials, query or
// fragment in the address, a certificate without its key, a non-tcp host.
func TestUpdateHost_ValidatesConnection(t *testing.T) {
	s, ctx := newStore(t)
	id, err := s.CreateHost(ctx, &Host{Name: "box", Kind: "tcp", Address: "tcp://10.0.0.5:2376"})
	if err != nil {
		t.Fatal(err)
	}
	ca, cert, key := testTLS(t)
	_, otherCert, _ := testTLS(t)
	for _, p := range []ConnectionPatch{
		{Address: strp("tcp://user:pass@10.0.0.5:2376")},
		{Address: strp("tcp://10.0.0.5:2376?x=1")},
		{Address: strp("tcp://10.0.0.5:2376?")}, // bare '?' (ForceQuery)
		{Address: strp("tcp://10.0.0.5:2376#frag")},
		{Address: strp("tcp://10.0.0.5:2376#")},
		{Address: strp("ssh://admin@10.0.0.5")},
		{Address: strp("TCP://10.0.0.5:2376")}, // net.Dial knows "tcp", not "TCP"
		{Address: strp("https://10.0.0.5:2376")},
		{Address: strp("tcp://10.0.0.5")}, // no port
		{TLSCert: strp(cert)},
		{TLSKey: strp(key)},
		{TLSCA: strp("not a certificate")},
		{TLSCert: strp(otherCert), TLSKey: strp(key)}, // not a pair
		{TLSCert: strp("garbage"), TLSKey: strp("garbage")},
		{Address: strp("unix:///run/docker.sock"), TLSCA: strp(ca)}, // a socket takes no TLS
	} {
		if _, err := s.UpdateHost(ctx, id, HostUpdate{Connection: &p}); !errors.Is(err, ErrInvalidConnection) {
			t.Errorf("%+v = %v, want ErrInvalidConnection", p, err)
		}
	}
	if h, _ := s.HostByID(ctx, id); h.Address != "tcp://10.0.0.5:2376" || h.TLSCert != "" || h.TLSKey != "" {
		t.Fatalf("a refused edit changed the host: %+v", h)
	}
	ssh, err := s.CreateHost(ctx, &Host{Name: "s", Kind: "ssh", Address: "deploy@box"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpdateHost(ctx, ssh, HostUpdate{Connection: &ConnectionPatch{TLSCA: strp(ca)}}); !errors.Is(err, ErrNotTCPHost) {
		t.Errorf("an ssh host's connection edit = %v, want ErrNotTCPHost", err)
	}
	// Valid: a path on a tcp address (the client's base path), and real TLS.
	if _, err := s.UpdateHost(ctx, id, HostUpdate{Connection: &ConnectionPatch{Address: strp("tcp://10.0.0.5:2376/prefix"), TLSCA: strp(ca), TLSCert: strp(cert), TLSKey: strp(key)}}); err != nil {
		t.Errorf("a valid edit with a path and real TLS = %v", err)
	}
}

// Omitted fields are merged with the row read inside the transaction, so an
// edit of one field doesn't write back another field's stale value.
func TestUpdateHost_MergesOmittedFieldsFromCurrentRow(t *testing.T) {
	s, ctx := newStore(t)
	id, err := s.CreateHost(ctx, &Host{Name: "box", Kind: "tcp", Address: "tcp://10.0.0.5:2376"})
	if err != nil {
		t.Fatal(err)
	}
	ca, _, _ := testTLS(t)
	if _, err := s.UpdateHost(ctx, id, HostUpdate{Connection: &ConnectionPatch{TLSCA: strp(ca)}}); err != nil {
		t.Fatal(err)
	}
	r, err := s.UpdateHost(ctx, id, HostUpdate{Connection: &ConnectionPatch{Address: strp("tcp://10.0.0.6:2376")}})
	if err != nil {
		t.Fatal(err)
	}
	if r.Old.TLSCA != ca || r.New.TLSCA != ca || r.Old.Address != "tcp://10.0.0.5:2376" {
		t.Errorf("result = %+v; want old/new from the current row", r)
	}
	if h, _ := s.HostByID(ctx, id); h.TLSCA != ca || h.Address != "tcp://10.0.0.6:2376" {
		t.Errorf("an address edit reverted the CA: %+v", h)
	}
}

// With TLS settings in the environment, EVERY stray local row that isn't a
// unix socket is quarantined with the no-tls code, whatever its address looks
// like: "TCP://" (url.Parse lowers the scheme), https://, a leading space.
// Otherwise an address-only edit could lift it without TLS, or it became an
// enabled plaintext host. Without env TLS, an upper-case scheme converts with
// the scheme lowercased.
func TestMigrateStrayLocalHosts_EnvTLSQuarantinesEveryNonSocket(t *testing.T) {
	s, ctx := newStore(t)
	if err := s.EnsureLocalHost(ctx); err != nil {
		t.Fatal(err)
	}
	insert := func(name, addr string) int64 {
		res, err := s.db.ExecContext(ctx, `INSERT INTO hosts (name, kind, address, created_at) VALUES (?, 'local', ?, '2026-01-01T00:00:00Z')`, name, addr)
		if err != nil {
			t.Fatal(err)
		}
		id, _ := res.LastInsertId()
		return id
	}
	strays := map[string]int64{
		"TCP://10.0.0.5:2376":   insert("upper", "TCP://10.0.0.5:2376"),
		"https://10.0.0.5:2376": insert("https", "https://10.0.0.5:2376"),
		" tcp://10.0.0.5:2376":  insert("space", " tcp://10.0.0.5:2376"),
		"ssh://admin@10.0.0.6":  insert("ssh", "ssh://admin@10.0.0.6"),
	}
	sock := insert("sock", "UNIX:///run/podman/podman.sock")
	if _, err := s.MigrateStrayLocalHosts(ctx, true); err != nil {
		t.Fatal(err)
	}
	for addr, id := range strays {
		h, _ := s.HostByID(ctx, id)
		if h.Kind != "tcp" || !h.Disabled || h.Quarantine == "" || h.QuarantineCode != QuarantineNoTLS {
			t.Errorf("SECURITY: %q under env TLS = kind %q disabled %v code %q; want tcp, disabled, no-tls quarantine", addr, h.Kind, h.Disabled, h.QuarantineCode)
		}
		// An address-only edit to a valid tcp address must not lift it.
		if r, err := s.UpdateHost(ctx, id, HostUpdate{Connection: &ConnectionPatch{Address: strp("tcp://10.0.0.5:2376")}}); err != nil || r.Lifted {
			t.Errorf("SECURITY: %q: an address-only edit = %+v, %v; want no lift", addr, r, err)
		}
	}
	if h, _ := s.HostByID(ctx, sock); h.Kind != "tcp" || h.Disabled || h.Quarantine != "" || h.Address != "unix:///run/podman/podman.sock" {
		t.Errorf("a unix socket under env TLS = %+v; want an enabled tcp host, scheme lowercased", h)
	}

	s2, ctx2 := newStore(t)
	if err := s2.EnsureLocalHost(ctx2); err != nil {
		t.Fatal(err)
	}
	res, err := s2.db.ExecContext(ctx2, `INSERT INTO hosts (name, kind, address, created_at) VALUES ('upper', 'local', 'TCP://10.0.0.5:2375', '2026-01-01T00:00:00Z')`)
	if err != nil {
		t.Fatal(err)
	}
	id, _ := res.LastInsertId()
	if _, err := s2.MigrateStrayLocalHosts(ctx2, false); err != nil {
		t.Fatal(err)
	}
	if h, _ := s2.HostByID(ctx2, id); h.Kind != "tcp" || h.Address != "tcp://10.0.0.5:2375" || h.Quarantine != "" {
		t.Errorf("TCP:// without env TLS = %+v; want tcp://10.0.0.5:2375, not quarantined", h)
	}
}

// A no-tls quarantine also lifts for a unix:// socket without TLS: it is
// local, nothing crosses the network. An unknown or empty code is strict:
// only TLS lifts it.
func TestUpdateHost_LiftRulesByCode(t *testing.T) {
	ca, _, _ := testTLS(t)
	sock := HostConnection{Address: "unix:///run/docker.sock"}
	plain := HostConnection{Address: "tcp://10.0.0.5:2376"}
	withCA := HostConnection{Address: "tcp://10.0.0.5:2376", TLSCA: ca}
	for _, c := range []struct {
		code string
		conn HostConnection
		want bool
	}{
		{QuarantineNoTLS, sock, true},
		{QuarantineNoTLS, plain, false},
		{QuarantineNoTLS, withCA, true},
		{QuarantineBadAddress, plain, true},
		{QuarantineBadAddress, HostConnection{Address: "ssh://x@h"}, false},
		{"", plain, false},
		{"", sock, false},
		{"", withCA, true},
		{"something-else", plain, false},
		{"something-else", withCA, true},
		{QuarantineNoTLS, HostConnection{Address: "TCP://10.0.0.5:2376", TLSCA: ca}, false},
	} {
		if got := liftsQuarantine(c.code, c.conn); got != c.want {
			t.Errorf("liftsQuarantine(%q, %+v) = %v, want %v", c.code, c.conn, got, c.want)
		}
	}
}

// Credentials an old row stored in its address never get shown: redaction
// doesn't depend on the address parsing as a URL.
func TestRedactAddress(t *testing.T) {
	for in, want := range map[string]string{
		"tcp://user:pass@10.0.0.5:2376": "tcp://10.0.0.5:2376",
		"tcp://u:p w@h:2375":            "tcp://h:2375",
		"u:p@h:2375":                    "h:2375",
		"tcp://u:p@h:2375/base":         "tcp://h:2375/base",
		"tcp://u:p/x@h:2375":            "<redacted>",
		"tcp://10.0.0.5:2376":           "tcp://10.0.0.5:2376",
		"unix:///run/docker.sock":       "unix:///run/docker.sock",
		"tcp://a@b:pa@ss@h:1":           "tcp://h:1",
		"tcp://h:2376?token=s3cret":     "tcp://h:2376?…",
		"tcp://h:2376/base#s3cret":      "tcp://h:2376/base?…",
		"tcp://u:p@h:2376?token=s3cret": "tcp://h:2376?…",
		"tcp://h:2376?":                 "tcp://h:2376?…",
		"h:2376#frag":                   "h:2376?…",
		"tcp://u:p?x@h:1":               "<redacted>",
	} {
		if got := RedactAddress(in); got != want {
			t.Errorf("RedactAddress(%q) = %q, want %q", in, got, want)
		}
	}
}

// The migration's log lines don't print a legacy address's credentials.
func TestMigrateStrayLocalHosts_LogRedactsCredentials(t *testing.T) {
	for _, envTLS := range []bool{false, true} {
		s, ctx := newStore(t)
		if err := s.EnsureLocalHost(ctx); err != nil {
			t.Fatal(err)
		}
		for i, addr := range []string{"tcp://deploy:hunter2@10.0.0.5:2375", "ssh://deploy:hunter2@10.0.0.6", "tcp://10.0.0.7:2375?token=hunter2", "TCP://10.0.0.8:2375#hunter2"} {
			if _, err := s.db.ExecContext(ctx, `INSERT INTO hosts (name, kind, address, created_at) VALUES (?, 'local', ?, '2026-01-01T00:00:00Z')`, fmt.Sprintf("legacy-%d", i), addr); err != nil {
				t.Fatal(err)
			}
		}
		msgs, err := s.MigrateStrayLocalHosts(ctx, envTLS)
		if err != nil {
			t.Fatal(err)
		}
		if len(msgs) < 4 {
			t.Fatalf("envTLS=%v: want a line per converted host, got %q", envTLS, msgs)
		}
		for _, m := range msgs {
			if strings.Contains(m, "hunter2") {
				t.Errorf("SECURITY: envTLS=%v log line prints credentials: %s", envTLS, m)
			}
		}
	}
}

// UpdateHost is one transaction: a failure after the connection is written
// leaves the whole host as it was.
func TestUpdateHost_FailureLeavesHostUnchanged(t *testing.T) {
	s, ctx := newStore(t)
	id, err := s.CreateHost(ctx, &Host{Name: "box", Kind: "tcp", Address: "tcp://10.0.0.5:2376", TLSCA: "OLD"})
	if err != nil {
		t.Fatal(err)
	}
	hostUpdateBetween = func() error { return errors.New("injected failure") }
	t.Cleanup(func() { hostUpdateBetween = nil })
	email := "ops@example.test"
	if _, err := s.UpdateHost(ctx, id, HostUpdate{AlertEmail: &email, Connection: &ConnectionPatch{Address: strp("tcp://10.9.9.9:2375")}}); err == nil {
		t.Fatal("expected the injected failure")
	}
	h, _ := s.HostByID(ctx, id)
	if h.Address != "tcp://10.0.0.5:2376" || h.TLSCA != "OLD" || h.AlertEmail != "" {
		t.Fatalf("a failed update was half applied: %+v", h)
	}
}

// Maintenance windows aimed at a stray local row were stored as host 0; after
// the conversion they still cover the local daemon. Every window naming host 0
// is listed for review — only when something was converted.
func TestMigrateStrayLocalHosts_ListsHost0MaintenanceWindows(t *testing.T) {
	s, ctx := newStore(t)
	if err := s.EnsureLocalHost(ctx); err != nil {
		t.Fatal(err)
	}
	uid, err := s.CreateUser(ctx, &User{Username: "opsuser", Role: "admin"})
	if err != nil {
		t.Fatal(err)
	}
	mk := func(name string, hosts []int64) int64 {
		id, err := s.CreateMaintenanceWindow(ctx, &MaintenanceWindow{
			Name: name, Reason: "r", AuthorID: uid, HostIDs: hosts,
			StartsAt: time.Now().Add(-time.Minute), EndsAt: time.Now().Add(time.Hour),
		})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	onLocal := mk("podman upgrade", []int64{0, 5})
	mk("remote only", []int64{5})
	mk("everything", nil)

	// Nothing to convert: nothing to review.
	if msgs, err := s.MigrateStrayLocalHosts(ctx, false); err != nil || len(msgs) != 0 {
		t.Fatalf("no stray rows → %q, %v; want nothing", msgs, err)
	}
	if _, err := s.db.ExecContext(ctx, `INSERT INTO hosts (name, kind, address, created_at) VALUES ('podman', 'local', 'unix:///run/podman/podman.sock', '2026-01-01T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	msgs, err := s.MigrateStrayLocalHosts(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	var windows []string
	for _, m := range msgs {
		if strings.HasPrefix(m, "maintenance window") {
			windows = append(windows, m)
		}
	}
	want := fmt.Sprintf("maintenance window %d (%q)", onLocal, "podman upgrade")
	if len(windows) != 1 || !strings.HasPrefix(windows[0], want) {
		t.Errorf("windows to review = %q; want exactly one starting %q", windows, want)
	}
}

// The migration converts a stray live only when its address, scheme
// lowercased, passes the check a new tcp host does (ValidateTCPAddress). A
// user and password in it must not survive into a live host: it is
// quarantined bad-address for an admin to enter the address again. With env
// TLS every stray that isn't a valid unix socket gets no-tls instead.
func TestMigrateStrayLocalHosts_ValidatesLikeANewHost(t *testing.T) {
	type want struct {
		live bool   // converted enabled, not quarantined
		addr string // stored address when live
		code string // quarantine code otherwise
	}
	cases := []struct {
		addr          string
		plain, envTLS want
	}{
		{"tcp://u:p@10.0.0.5:2376", want{code: QuarantineBadAddress}, want{code: QuarantineNoTLS}},
		{"TCP://u@10.0.0.5:2376", want{code: QuarantineBadAddress}, want{code: QuarantineNoTLS}},
		{"tcp://10.0.0.5:2376/proxy", want{live: true, addr: "tcp://10.0.0.5:2376/proxy"}, want{code: QuarantineNoTLS}},
		{"Tcp://10.0.0.5:2376/proxy", want{live: true, addr: "tcp://10.0.0.5:2376/proxy"}, want{code: QuarantineNoTLS}},
		{"tcp://10.0.0.5:2376?x=1", want{code: QuarantineBadAddress}, want{code: QuarantineNoTLS}},
		{"unix:/x.sock", want{code: QuarantineBadAddress}, want{code: QuarantineNoTLS}},
		{"unix://u@/x.sock", want{code: QuarantineBadAddress}, want{code: QuarantineNoTLS}},
		{"unix:///run/user/1000/docker.sock", want{live: true, addr: "unix:///run/user/1000/docker.sock"}, want{live: true, addr: "unix:///run/user/1000/docker.sock"}},
	}
	for _, envTLS := range []bool{false, true} {
		s, ctx := newStore(t)
		if err := s.EnsureLocalHost(ctx); err != nil {
			t.Fatal(err)
		}
		ids := map[string]int64{}
		for i, c := range cases {
			res, err := s.db.ExecContext(ctx, `INSERT INTO hosts (name, kind, address, created_at) VALUES (?, 'local', ?, '2026-01-01T00:00:00Z')`, fmt.Sprintf("s%d", i), c.addr)
			if err != nil {
				t.Fatal(err)
			}
			ids[c.addr], _ = res.LastInsertId()
		}
		if _, err := s.MigrateStrayLocalHosts(ctx, envTLS); err != nil {
			t.Fatal(err)
		}
		for _, c := range cases {
			w := c.plain
			if envTLS {
				w = c.envTLS
			}
			h, err := s.HostByID(ctx, ids[c.addr])
			if err != nil {
				t.Fatal(err)
			}
			if h.Kind != "tcp" {
				t.Errorf("envTLS=%v %q: kind %q, want tcp", envTLS, c.addr, h.Kind)
			}
			if w.live {
				if h.Disabled || h.Quarantine != "" || h.Address != w.addr {
					t.Errorf("envTLS=%v %q = disabled %v quarantine %q address %q; want live %q", envTLS, c.addr, h.Disabled, h.Quarantine, h.Address, w.addr)
				}
				continue
			}
			if !h.Disabled || h.Quarantine == "" || h.QuarantineCode != w.code {
				t.Errorf("SECURITY: envTLS=%v %q = disabled %v code %q; want disabled, quarantined %q", envTLS, c.addr, h.Disabled, h.QuarantineCode, w.code)
			}
		}
	}
}

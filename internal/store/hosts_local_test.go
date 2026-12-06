package store

import (
	"errors"
	"strings"
	"testing"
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

	msgs, err := s.MigrateStrayLocalHosts(ctx)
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
	if again, err := s.MigrateStrayLocalHosts(ctx); err != nil || len(again) != 0 {
		t.Errorf("second run = %q, %v; want nothing", again, err)
	}
}

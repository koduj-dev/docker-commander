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

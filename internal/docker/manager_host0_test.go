package docker

import (
	"database/sql"
	"errors"
	"io"
	"path/filepath"
	"strings"
	"testing"

	"github.com/moby/moby/client"
	_ "modernc.org/sqlite"

	"github.com/koduj-dev/docker-commander/internal/store"
)

// PENTEST (GHSA-9cp3-6qrv-wpvq): host 0 is "the local daemon" to every scope
// check — RBAC's Grant.HasHost and MCP token narrowing allow it unconditionally.
// So the Manager must never resolve 0 to anything else. With the local row
// deleted, it used to fall back to the first host row: a caller scoped to one
// host reached an arbitrary remote one by omitting ?host=.
func TestPentestHost0_NeverResolvesToARemoteHost(t *testing.T) {
	m, remoteID := managerFixture(t, "tcp://10.255.255.1:2375") // no local row
	var built []int64
	m.newClient = func(h *store.Host) (*client.Client, io.Closer, error) {
		built = append(built, h.ID)
		return buildClient(h)
	}

	_, err := m.Client(t.Context(), 0)
	if !errors.Is(err, ErrNoLocalHost) {
		t.Errorf("host 0 with no local row: err = %v, want ErrNoLocalHost", err)
	}
	for _, id := range built {
		if id == remoteID {
			t.Fatalf("SECURITY: host 0 resolved to remote host %d", remoteID)
		}
	}

	// With a local row, host 0 is that row.
	if err := m.store.EnsureLocalHost(t.Context()); err != nil {
		t.Fatal(err)
	}
	local, err := m.defaultHostID(t.Context())
	if err != nil || local == remoteID {
		t.Fatalf("with a local row, host 0 must resolve to it: id=%d err=%v", local, err)
	}
}

// A local row's Address must never steer the client: host 0 is in every scope,
// so only the operator's environment (DOCKER_HOST) decides where "local" is.
// Old databases may hold a local row with an address (GHSA-9cp3-6qrv-wpvq).
func TestPentestLocalRowAddressIsIgnored(t *testing.T) {
	t.Setenv("DOCKER_HOST", "")
	c, _, err := buildClient(&store.Host{Kind: "local", Address: "tcp://10.255.255.9:2375"})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if strings.Contains(c.DaemonHost(), "10.255.255.9") {
		t.Fatalf("SECURITY: a local row's address steered the client to %s", c.DaemonHost())
	}
}

// PENTEST (Codex review 2026-12-06 #3): a converted local row that relied on
// TLS from the environment is quarantined, because as a tcp host its stored
// settings would dial the daemon in plain HTTP. Disabled alone only stopped the
// monitor; every direct operation still built a client for it. No client, no
// compose environment and no SSH dial may be made for a quarantined host.
func TestPentestQuarantinedHostIsNeverDialled(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "dc.db")
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	id, err := st.CreateHost(t.Context(), &store.Host{Name: "remote", Kind: "tcp", Address: "tcp://10.255.255.1:2376"})
	if err != nil {
		t.Fatal(err)
	}
	// Only the startup migration quarantines a host; set the column the way it
	// does.
	setHostQuarantine(t, dbPath, id, "address can not be dialled", store.QuarantineBadAddress)
	m := NewManager(st)
	t.Cleanup(m.Close)
	built := 0
	m.newClient = func(h *store.Host) (*client.Client, io.Closer, error) {
		built++
		return buildClient(h)
	}
	if _, err := m.Client(t.Context(), id); !errors.Is(err, ErrHostQuarantined) {
		t.Errorf("Client on a quarantined host: err = %v, want ErrHostQuarantined", err)
	}
	if built != 0 {
		t.Fatalf("SECURITY: a client was built for a quarantined host (%d times)", built)
	}

	h, err := m.store.HostByID(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	if env, cleanup, err := ComposeHostEnv(h); !errors.Is(err, ErrHostQuarantined) {
		cleanup()
		t.Errorf("SECURITY: ComposeHostEnv on a quarantined host = %v, %v; want ErrHostQuarantined", env, err)
	}
	if _, err := m.sshClientFor(id, h); !errors.Is(err, ErrHostQuarantined) {
		t.Errorf("sshClientFor on a quarantined host: err = %v, want ErrHostQuarantined", err)
	}

	// New connection settings lift the quarantine, and the host dials again.
	addr := "tcp://10.255.255.1:2375"
	if _, err := m.store.UpdateHost(t.Context(), id, store.HostUpdate{Connection: &store.ConnectionPatch{Address: &addr}}); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Client(t.Context(), id); err != nil || built != 1 {
		t.Errorf("after a connection edit: err = %v, clients built = %d; want a client", err, built)
	}

	// Disabled without a quarantine keeps its narrower meaning: the host is
	// still reachable for direct operations.
	m2, id2 := managerFixture(t, "tcp://10.255.255.2:2375")
	if err := m2.store.SetHostDisabled(t.Context(), id2, true); err != nil {
		t.Fatal(err)
	}
	if _, err := m2.Client(t.Context(), id2); err != nil {
		t.Errorf("an ordinary disabled host must still get a client: %v", err)
	}
}

// setHostQuarantine writes hosts.quarantine directly, as
// store.MigrateStrayLocalHosts does at startup (nothing else sets it).
func setHostQuarantine(t *testing.T, dbPath string, id int64, reason, code string) {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+dbPath+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.ExecContext(t.Context(), `UPDATE hosts SET quarantine = ?, quarantine_code = ? WHERE id = ?`, reason, code, id); err != nil {
		t.Fatal(err)
	}
}

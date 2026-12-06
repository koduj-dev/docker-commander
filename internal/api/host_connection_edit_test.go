package api

import (
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	_ "modernc.org/sqlite"

	"github.com/koduj-dev/docker-commander/internal/config"
	"github.com/koduj-dev/docker-commander/internal/docker"
	"github.com/koduj-dev/docker-commander/internal/store"
)

// connEditFixture is a server over a file-backed store holding one tcp host,
// quarantined the way the startup migration does it, plus an admin.
func connEditFixture(t *testing.T) (srv *Server, st *store.Store, hostID, admin int64) {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "dc.db")
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	ctx := context.Background()
	srv = &Server{cfg: config.Config{}, store: st, docker: docker.NewManager(st)}
	t.Cleanup(srv.docker.Close)
	hostID, err = st.CreateHost(ctx, &store.Host{Name: "tls", Kind: "tcp", Address: "tcp://10.255.255.5:2376", TLSCA: "OLDCA"})
	if err != nil {
		t.Fatal(err)
	}
	setHostQuarantine(t, dbPath, hostID, "needs its certificates")
	admin, err = st.CreateUser(ctx, &store.User{Username: "root", Role: "admin"})
	if err != nil {
		t.Fatal(err)
	}
	return srv, st, hostID, admin
}

// setHostQuarantine writes hosts.quarantine directly, as
// store.MigrateStrayLocalHosts does at startup (nothing else sets it).
func setHostQuarantine(t *testing.T, dbPath string, id int64, reason string) {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+dbPath+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.ExecContext(context.Background(), `UPDATE hosts SET quarantine = ? WHERE id = ?`, reason, id); err != nil {
		t.Fatal(err)
	}
}

func patchHost(t *testing.T, srv *Server, hostID, uid int64, role, body string) *httptest.ResponseRecorder {
	t.Helper()
	id := strconv.FormatInt(hostID, 10)
	req := httptest.NewRequest("PATCH", "/api/hosts/"+id, strings.NewReader(body)).
		WithContext(chiParam(ctxAs(uid, role), "id", id))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	srv.handleUpdateHost(rec, req)
	return rec
}

// A quarantined host (a converted local row that lost its TLS settings) is
// fixed by editing its connection settings in place — projects keep pointing at
// its id. Enabling it, or editing its alert email, must not lift the quarantine.
func TestUpdateHost_ConnectionEditLiftsQuarantine(t *testing.T) {
	srv, st, id, admin := connEditFixture(t)
	ctx := context.Background()
	host := func() *store.Host {
		t.Helper()
		h, err := st.HostByID(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return h
	}

	for _, body := range []string{`{"disabled":false}`, `{"alertEmail":"ops@example.test"}`} {
		if rec := patchHost(t, srv, id, admin, "admin", body); rec.Code != http.StatusOK {
			t.Fatalf("PATCH %s → %d (%s)", body, rec.Code, rec.Body.String())
		}
		if host().Quarantine == "" {
			t.Fatalf("SECURITY: PATCH %s lifted the quarantine without new connection settings", body)
		}
	}

	// The admin adds the certificates: the quarantine is lifted, the address
	// kept, and the audit entry says what changed without the values.
	if rec := patchHost(t, srv, id, admin, "admin", `{"tlsCa":"CA","tlsCert":"CERT","tlsKey":"SECRETKEY"}`); rec.Code != http.StatusOK {
		t.Fatalf("TLS edit → %d (%s)", rec.Code, rec.Body.String())
	}
	h := host()
	if h.Quarantine != "" || h.TLSCA != "CA" || h.TLSCert != "CERT" || h.TLSKey != "SECRETKEY" || h.Address != "tcp://10.255.255.5:2376" {
		t.Fatalf("TLS edit not applied (address kept, quarantine lifted): %+v", h)
	}
	entries, err := st.RecentAudit(ctx, 10, 0, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	var detail string
	for _, e := range entries {
		if e.Action == "host.connection" {
			detail = e.Detail
			break
		}
	}
	for _, want := range []string{"address tcp://10.255.255.5:2376 -> tcp://10.255.255.5:2376", "TLS changed: ca, cert, key", "quarantine lifted"} {
		if !strings.Contains(detail, want) {
			t.Errorf("audit detail %q lacks %q", detail, want)
		}
	}
	for _, secret := range []string{"SECRETKEY", "CERT", "OLDCA"} {
		if strings.Contains(detail, secret) {
			t.Errorf("SECURITY: audit detail carries a TLS value (%q): %q", secret, detail)
		}
	}

	// Editing only the address: applied, TLS kept.
	if rec := patchHost(t, srv, id, admin, "admin", `{"address":"unix:///run/docker.sock"}`); rec.Code != http.StatusOK {
		t.Fatalf("address edit → %d (%s)", rec.Code, rec.Body.String())
	}
	if h := host(); h.Address != "unix:///run/docker.sock" || h.TLSCA != "CA" {
		t.Fatalf("address edit not applied: %+v", h)
	}
}

// A connection edit's new address must be dialable: unix:///path or
// tcp://host:port. ssh:// on a tcp host, an empty address and junk are refused
// and nothing is written.
func TestUpdateHost_ConnectionEditRefusesUndialableAddress(t *testing.T) {
	srv, st, id, admin := connEditFixture(t)
	for _, addr := range []string{"ssh://admin@10.0.0.6", "", "10.0.0.6:2375", "tcp://10.0.0.6", "unix://docker.sock"} {
		body := `{"address":"` + addr + `","tlsCa":"NEW"}`
		if rec := patchHost(t, srv, id, admin, "admin", body); rec.Code != http.StatusBadRequest {
			t.Errorf("address %q → %d, want 400", addr, rec.Code)
		}
	}
	h, _ := st.HostByID(context.Background(), id)
	if h.Address != "tcp://10.255.255.5:2376" || h.TLSCA != "OLDCA" || h.Quarantine == "" {
		t.Fatalf("SECURITY: a refused edit changed the host: %+v", h)
	}
}

// PENTEST: repointing a host keeps its id, so its projects and every user's
// deploys follow the new address. A non-admin — even one with Hosts write on
// every host — could aim it at their own daemon and collect deploy secrets and
// registry credentials, or strip its TLS. Admin only.
func TestPentestUpdateHost_ConnectionEditIsAdminOnly(t *testing.T) {
	srv, st, id, _ := connEditFixture(t)
	ctx := context.Background()
	uid, err := st.CreateUser(ctx, &store.User{Username: "ops", Role: "user"})
	if err != nil {
		t.Fatal(err)
	}
	// Hosts write on EVERY host (an unscoped role).
	roleID, err := st.CreateRole(ctx, &store.Role{Name: "HostsEverywhere", Sections: []store.RoleSection{{Section: "hosts", Write: true}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetUserRoles(ctx, uid, []int64{roleID}); err != nil {
		t.Fatal(err)
	}
	for _, body := range []string{
		`{"address":"tcp://10.66.66.66:2375"}`,
		`{"tlsCa":"","tlsCert":"","tlsKey":""}`,
		`{"address":"tcp://10.66.66.66:2375","alertEmail":"x@example.test"}`,
	} {
		if rec := patchHost(t, srv, id, uid, "user", body); rec.Code != http.StatusForbidden {
			t.Errorf("SECURITY: a non-admin Hosts writer sent %s → %d, want 403 (%s)", body, rec.Code, rec.Body.String())
		}
	}
	h, _ := st.HostByID(ctx, id)
	if h.Address != "tcp://10.255.255.5:2376" || h.TLSCA != "OLDCA" || h.AlertEmail != "" || h.Quarantine == "" {
		t.Fatalf("SECURITY: a refused edit wrote something: %+v", h)
	}
	// The same writer may still change what Hosts write covers.
	if rec := patchHost(t, srv, id, uid, "user", `{"alertEmail":"ops@example.test"}`); rec.Code != http.StatusOK {
		t.Errorf("a Hosts writer changing the alert email → %d (%s)", rec.Code, rec.Body.String())
	}
}

// Only a tcp host's connection settings are editable: an ssh host's pinned key
// belongs to its address.
func TestUpdateHost_ConnectionEditRefusesSSH(t *testing.T) {
	srv, st, _, admin := connEditFixture(t)
	ctx := context.Background()
	id, err := st.CreateHost(ctx, &store.Host{Name: "box", Kind: "ssh", Address: "deploy@box.lan"})
	if err != nil {
		t.Fatal(err)
	}
	if rec := patchHost(t, srv, id, admin, "admin", `{"address":"tcp://10.0.0.7:2375"}`); rec.Code != http.StatusBadRequest {
		t.Errorf("editing an ssh host's address → %d, want 400", rec.Code)
	}
	if h, _ := st.HostByID(ctx, id); h.Address != "deploy@box.lan" {
		t.Errorf("SECURITY: an ssh host was repointed under its pinned key: %q", h.Address)
	}
}

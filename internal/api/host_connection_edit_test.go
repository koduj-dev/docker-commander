package api

import (
	"context"
	"database/sql"
	"encoding/json"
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

const migratedAddr = "tcp://10.255.255.5:2376"

// connEditFixture is a server over a file-backed store holding one host in
// exactly the shape the startup migration leaves a no-TLS conversion: kind
// tcp, a dialable tcp:// address, NO TLS settings of its own, disabled and
// quarantined with the no-tls code. Plus an admin.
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
	hostID, err = st.CreateHost(ctx, &store.Host{Name: "tls", Kind: "tcp", Address: migratedAddr, Disabled: true})
	if err != nil {
		t.Fatal(err)
	}
	setHostQuarantine(t, dbPath, hostID, "needs its certificates", store.QuarantineNoTLS)
	admin, err = st.CreateUser(ctx, &store.User{Username: "root", Role: "admin"})
	if err != nil {
		t.Fatal(err)
	}
	return srv, st, hostID, admin
}

// setHostQuarantine writes the quarantine columns directly, as
// store.MigrateStrayLocalHosts does at startup (nothing else sets them).
func setHostQuarantine(t *testing.T, dbPath string, id int64, reason, code string) {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+dbPath+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.ExecContext(context.Background(), `UPDATE hosts SET quarantine = ?, quarantine_code = ? WHERE id = ?`, reason, code, id); err != nil {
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

type patchHostResult struct {
	OK         bool    `json:"ok"`
	Quarantine *string `json:"quarantine"`
	Lifted     *bool   `json:"lifted"`
}

// patchResult decodes a PATCH /api/hosts/{id} response; both quarantine and
// lifted must be present.
func patchResult(t *testing.T, rec *httptest.ResponseRecorder) struct {
	Quarantine string
	Lifted     bool
} {
	t.Helper()
	var r patchHostResult
	if err := json.Unmarshal(rec.Body.Bytes(), &r); err != nil {
		t.Fatalf("PATCH response %q: %v", rec.Body.String(), err)
	}
	if !r.OK || r.Quarantine == nil || r.Lifted == nil {
		t.Fatalf("PATCH response %q lacks ok/quarantine/lifted", rec.Body.String())
	}
	return struct {
		Quarantine string
		Lifted     bool
	}{*r.Quarantine, *r.Lifted}
}

func lastAuditDetail(t *testing.T, st *store.Store, action string) string {
	t.Helper()
	entries, err := st.RecentAudit(context.Background(), 20, 0, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.Action == action {
			return e.Detail
		}
	}
	return ""
}

// A host quarantined because its TLS came from the environment is fixed by
// giving it TLS of its own, in place — projects keep pointing at its id.
// Enabling it, editing its alert email, re-saving its address or clearing its
// CA would leave it dialling plain HTTP, so none of them lift the quarantine.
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

	for _, body := range []string{
		`{"disabled":false}`,
		`{"alertEmail":"ops@example.test"}`,
		`{"address":"` + migratedAddr + `"}`,
		`{"tlsCa":""}`,
	} {
		rec := patchHost(t, srv, id, admin, "admin", body)
		if rec.Code != http.StatusOK {
			t.Fatalf("PATCH %s → %d (%s)", body, rec.Code, rec.Body.String())
		}
		// The response says the edit did not lift, and why the host is still
		// quarantined.
		if got := patchResult(t, rec); got.Lifted || got.Quarantine != host().Quarantine || got.Quarantine == "" {
			t.Fatalf("PATCH %s response = %+v; want lifted false and the remaining reason", body, got)
		}
		if host().Quarantine == "" {
			t.Fatalf("SECURITY: PATCH %s lifted a no-TLS quarantine while the host still dials plain HTTP", body)
		}
	}
	// A key alone is refused (no certificate to go with it), nothing written.
	if rec := patchHost(t, srv, id, admin, "admin", `{"tlsKey":"K"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("a key without a certificate → %d, want 400", rec.Code)
	}
	if h := host(); h.TLSKey != "" || h.Quarantine == "" {
		t.Fatalf("SECURITY: a refused key-only edit wrote something: %+v", h)
	}

	// Broken PEMs are an honest 400, not a lifted host that never connects.
	if rec := patchHost(t, srv, id, admin, "admin", `{"tlsCa":"CA","tlsCert":"CERT","tlsKey":"KEY"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("unparseable PEMs → %d, want 400", rec.Code)
	}
	if host().Quarantine == "" {
		t.Fatal("SECURITY: unparseable PEMs lifted the quarantine")
	}

	// The admin adds real TLS: lifted, address kept, and the audit entry says
	// what changed without the values.
	ca, cert, key := testTLS(t)
	body, _ := json.Marshal(map[string]string{"tlsCa": ca, "tlsCert": cert, "tlsKey": key})
	rec := patchHost(t, srv, id, admin, "admin", string(body))
	if rec.Code != http.StatusOK {
		t.Fatalf("TLS edit → %d (%s)", rec.Code, rec.Body.String())
	}
	if got := patchResult(t, rec); !got.Lifted || got.Quarantine != "" {
		t.Fatalf("lifting TLS edit response = %+v; want lifted true, no quarantine left", got)
	}
	h := host()
	if h.Quarantine != "" || h.TLSCA != ca || h.TLSCert != cert || h.TLSKey != key || h.Address != migratedAddr {
		t.Fatalf("TLS edit not applied (address kept, quarantine lifted): %+v", h)
	}
	detail := lastAuditDetail(t, st, "host.connection")
	for _, want := range []string{"address " + migratedAddr + " -> " + migratedAddr, "TLS changed: ca, cert, key", "quarantine lifted"} {
		if !strings.Contains(detail, want) {
			t.Errorf("audit detail %q lacks %q", detail, want)
		}
	}
	for _, secret := range []string{key, cert, "PRIVATE KEY", "CERTIFICATE"} {
		if strings.Contains(detail, secret) {
			t.Errorf("SECURITY: audit detail carries a TLS value: %q", detail)
		}
	}
}

// A connection edit's new address must be unix:///path or tcp://host:port with
// no credentials, query or fragment; a certificate needs its key. Refused edits
// write nothing.
func TestUpdateHost_ConnectionEditRefusesInvalidSettings(t *testing.T) {
	srv, st, id, admin := connEditFixture(t)
	for _, body := range []string{
		`{"address":"ssh://admin@10.0.0.6","tlsCa":"NEW"}`,
		`{"address":"","tlsCa":"NEW"}`,
		`{"address":"10.0.0.6:2375"}`,
		`{"address":"tcp://10.0.0.6"}`,
		`{"address":"unix://docker.sock"}`,
		`{"address":"tcp://user:pass@10.0.0.6:2375"}`,
		`{"address":"tcp://10.0.0.6:2375?tls=1"}`,
		`{"address":"tcp://10.0.0.6:2375#x"}`,
		`{"address":"tcp://10.0.0.6:2375?"}`,
		`{"address":"TCP://10.0.0.6:2375"}`,
		`{"address":"https://10.0.0.6:2376"}`,
		`{"tlsCert":"CERT"}`,
		`{"tlsCa":"not a certificate"}`,
	} {
		if rec := patchHost(t, srv, id, admin, "admin", body); rec.Code != http.StatusBadRequest {
			t.Errorf("%s → %d, want 400", body, rec.Code)
		}
	}
	h, _ := st.HostByID(context.Background(), id)
	if h.Address != migratedAddr || h.TLSCA != "" || h.TLSCert != "" || h.Quarantine == "" {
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
		`{"tlsCa":"CA","tlsCert":"CERT","tlsKey":"KEY"}`,
		`{"address":"tcp://10.66.66.66:2375","alertEmail":"x@example.test"}`,
	} {
		if rec := patchHost(t, srv, id, uid, "user", body); rec.Code != http.StatusForbidden {
			t.Errorf("SECURITY: a non-admin Hosts writer sent %s → %d, want 403 (%s)", body, rec.Code, rec.Body.String())
		}
	}
	h, _ := st.HostByID(ctx, id)
	if h.Address != migratedAddr || h.TLSCA != "" || h.AlertEmail != "" || h.Quarantine == "" {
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

// A connection edit drops the cached client: the next operation must dial the
// new address, not keep using the old one.
func TestUpdateHost_ConnectionEditRebuildsTheClient(t *testing.T) {
	srv, st, _, admin := connEditFixture(t)
	ctx := context.Background()
	id, err := st.CreateHost(ctx, &store.Host{Name: "plain", Kind: "tcp", Address: "tcp://10.255.255.7:2375"})
	if err != nil {
		t.Fatal(err)
	}
	before, err := srv.docker.Client(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if rec := patchHost(t, srv, id, admin, "admin", `{"address":"tcp://10.255.255.8:2375"}`); rec.Code != http.StatusOK {
		t.Fatalf("address edit → %d (%s)", rec.Code, rec.Body.String())
	}
	after, err := srv.docker.Client(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if after == before || !strings.Contains(after.DaemonHost(), "10.255.255.8") {
		t.Fatalf("SECURITY: after repointing, the cached client still dials %s", after.DaemonHost())
	}
}

// An address an older version stored with credentials never reaches the
// audit log.
func TestUpdateHost_AuditRedactsStoredCredentials(t *testing.T) {
	srv, st, _, admin := connEditFixture(t)
	ctx := context.Background()
	id, err := st.CreateHost(ctx, &store.Host{Name: "old", Kind: "tcp", Address: "tcp://deploy:hunter2@10.0.0.9:2375"})
	if err != nil {
		t.Fatal(err)
	}
	if rec := patchHost(t, srv, id, admin, "admin", `{"address":"tcp://10.0.0.9:2375"}`); rec.Code != http.StatusOK {
		t.Fatalf("address edit → %d (%s)", rec.Code, rec.Body.String())
	}
	detail := lastAuditDetail(t, st, "host.connection")
	if detail == "" || strings.Contains(detail, "hunter2") || strings.Contains(detail, "deploy:") {
		t.Fatalf("SECURITY: audit detail = %q; want it without the stored credentials", detail)
	}

	// A token in an old address's query or fragment doesn't reach it either.
	id, err = st.CreateHost(ctx, &store.Host{Name: "old-query", Kind: "tcp", Address: "tcp://10.0.0.9:2375?token=tok123#tok456"})
	if err != nil {
		t.Fatal(err)
	}
	if rec := patchHost(t, srv, id, admin, "admin", `{"address":"tcp://10.0.0.9:2375"}`); rec.Code != http.StatusOK {
		t.Fatalf("address edit → %d (%s)", rec.Code, rec.Body.String())
	}
	detail = lastAuditDetail(t, st, "host.connection")
	if !strings.Contains(detail, "address tcp://10.0.0.9:2375?… -> tcp://10.0.0.9:2375") || strings.Contains(detail, "tok123") || strings.Contains(detail, "tok456") {
		t.Fatalf("SECURITY: audit detail = %q; want the old query left out with a marker", detail)
	}
}

// Creating a tcp host follows the same rules as editing one.
func TestCreateHost_ValidatesTCPConnection(t *testing.T) {
	srv, st, _, admin := connEditFixture(t)
	create := func(body string) int {
		req := httptest.NewRequest("POST", "/api/hosts", strings.NewReader(body)).WithContext(ctxAs(admin, "admin"))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		srv.handleCreateHost(rec, req)
		return rec.Code
	}
	for _, addr := range []string{"tcp://user:pass@10.0.0.9:2375", "tcp://10.0.0.9:2375?x", "tcp://10.0.0.9:2375#f", "10.0.0.9:2375", ""} {
		if code := create(`{"name":"bad","kind":"tcp","address":"` + addr + `"}`); code != http.StatusBadRequest {
			t.Errorf("creating a tcp host at %q → %d, want 400", addr, code)
		}
	}
	if code := create(`{"name":"bad","kind":"tcp","address":"tcp://10.0.0.9:2376","tlsCert":"CERT"}`); code != http.StatusBadRequest {
		t.Errorf("a certificate without its key → %d, want 400", code)
	}
	hosts, _ := st.ListHosts(context.Background())
	for _, h := range hosts {
		if h.Name == "bad" {
			t.Fatalf("a refused create left a row: %+v", h)
		}
	}
	ca, cert, key := testTLS(t)
	_, otherCert, _ := testTLS(t)
	for name, b := range map[string]map[string]string{
		"unparseable CA":       {"address": "tcp://10.0.0.9:2376", "tlsCa": "CA"},
		"mismatched pair":      {"address": "tcp://10.0.0.9:2376", "tlsCert": otherCert, "tlsKey": key},
		"socket with TLS":      {"address": "unix:///run/docker.sock", "tlsCa": ca},
		"upper-case scheme":    {"address": "TCP://10.0.0.9:2376"},
		"http(s) scheme":       {"address": "https://10.0.0.9:2376"},
		"missing port":         {"address": "tcp://10.0.0.9"},
		"bare query separator": {"address": "tcp://10.0.0.9:2375?"},
	} {
		b["name"], b["kind"] = "bad", "tcp"
		body, _ := json.Marshal(b)
		if code := create(string(body)); code != http.StatusBadRequest {
			t.Errorf("%s → %d, want 400", name, code)
		}
	}
	hosts, _ = st.ListHosts(context.Background())
	for _, h := range hosts {
		if h.Name == "bad" {
			t.Fatalf("a refused create left a row: %+v", h)
		}
	}
	for i, b := range []map[string]string{
		{"address": "tcp://10.0.0.9:2376", "tlsCa": ca, "tlsCert": cert, "tlsKey": key},
		{"address": "tcp://10.0.0.9:2375/prefix"}, // a path is the client's base path
		{"address": "unix:///run/user/1000/docker.sock"},
	} {
		b["name"], b["kind"] = "good"+strconv.Itoa(i), "tcp"
		body, _ := json.Marshal(b)
		if code := create(string(body)); code != http.StatusOK {
			t.Errorf("valid tcp host %v → %d, want 200", b["address"], code)
		}
	}
}

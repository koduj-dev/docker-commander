package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/koduj-dev/docker-commander/internal/config"
	"github.com/koduj-dev/docker-commander/internal/docker"
	"github.com/koduj-dev/docker-commander/internal/store"
)

// A quarantined host (a converted local row that lost its TLS settings) is
// fixed by editing its connection settings in place — projects keep pointing at
// its id. Enabling it, or editing its alert email, must not lift the quarantine;
// only new connection settings do.
func TestUpdateHost_ConnectionEditLiftsQuarantine(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	ctx := context.Background()
	srv := &Server{cfg: config.Config{}, store: st, docker: docker.NewManager(st)}
	t.Cleanup(srv.docker.Close)

	id, err := st.CreateHost(ctx, &store.Host{Name: "tls", Kind: "tcp", Address: "tcp://10.255.255.5:2376"})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.QuarantineHost(ctx, id, "needs its certificates"); err != nil {
		t.Fatal(err)
	}
	admin, err := st.CreateUser(ctx, &store.User{Username: "root", Role: "admin"})
	if err != nil {
		t.Fatal(err)
	}
	patch := func(uid int64, role, body string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest("PATCH", "/api/hosts/"+strconv.FormatInt(id, 10), strings.NewReader(body)).
			WithContext(chiParam(ctxAs(uid, role), "id", strconv.FormatInt(id, 10)))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		srv.handleUpdateHost(rec, req)
		return rec
	}
	quarantined := func() bool {
		t.Helper()
		h, err := st.HostByID(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return h.Quarantine != ""
	}

	for _, body := range []string{`{"disabled":false}`, `{"alertEmail":"ops@example.test"}`} {
		if rec := patch(admin, "admin", body); rec.Code != http.StatusOK {
			t.Fatalf("PATCH %s → %d (%s)", body, rec.Code, rec.Body.String())
		}
		if !quarantined() {
			t.Fatalf("SECURITY: PATCH %s lifted the quarantine without new connection settings", body)
		}
	}

	// A Hosts writer on this host alone may not repoint it: that is as wide as
	// adding a host.
	uid, err := st.CreateUser(ctx, &store.User{Username: "scoped", Role: "user"})
	if err != nil {
		t.Fatal(err)
	}
	roleID, err := st.CreateRole(ctx, &store.Role{Name: "OneHost", Sections: []store.RoleSection{{Section: "hosts", Write: true}}, HostIDs: []int64{id}})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetUserRoles(ctx, uid, []int64{roleID}); err != nil {
		t.Fatal(err)
	}
	if rec := patch(uid, "user", `{"address":"tcp://10.255.255.66:2375"}`); rec.Code != http.StatusForbidden {
		t.Errorf("SECURITY: a one-host Hosts writer repointed the host → %d, want 403 (%s)", rec.Code, rec.Body.String())
	}
	if h, _ := st.HostByID(ctx, id); h.Address != "tcp://10.255.255.5:2376" || h.Quarantine == "" {
		t.Fatalf("SECURITY: a refused edit changed the host: %+v", h)
	}

	// The admin adds the certificates: the quarantine is lifted and the host
	// dials again.
	if rec := patch(admin, "admin", `{"tlsCa":"CA","tlsCert":"CERT","tlsKey":"KEY"}`); rec.Code != http.StatusOK {
		t.Fatalf("TLS edit → %d (%s)", rec.Code, rec.Body.String())
	}
	h, err := st.HostByID(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if h.Quarantine != "" || h.TLSCA != "CA" || h.TLSCert != "CERT" || h.TLSKey != "KEY" || h.Address != "tcp://10.255.255.5:2376" {
		t.Fatalf("TLS edit not applied (address kept, quarantine lifted): %+v", h)
	}
	// Re-quarantine and edit only the address: also lifts it.
	if err := st.QuarantineHost(ctx, id, "again"); err != nil {
		t.Fatal(err)
	}
	if rec := patch(admin, "admin", `{"address":"tcp://10.255.255.6:2375"}`); rec.Code != http.StatusOK {
		t.Fatalf("address edit → %d (%s)", rec.Code, rec.Body.String())
	}
	if h, _ := st.HostByID(ctx, id); h.Quarantine != "" || h.Address != "tcp://10.255.255.6:2375" || h.TLSCA != "CA" {
		t.Fatalf("address edit not applied: %+v", h)
	}

	if rec := patch(admin, "admin", `{"address":""}`); rec.Code != http.StatusBadRequest {
		t.Errorf("an empty address → %d, want 400", rec.Code)
	}
}

// Only a tcp host's connection settings are editable: an ssh host's pinned key
// belongs to its address.
func TestUpdateHost_ConnectionEditRefusesSSH(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	ctx := context.Background()
	srv := &Server{cfg: config.Config{}, store: st, docker: docker.NewManager(st)}
	t.Cleanup(srv.docker.Close)
	id, err := st.CreateHost(ctx, &store.Host{Name: "box", Kind: "ssh", Address: "deploy@box.lan"})
	if err != nil {
		t.Fatal(err)
	}
	admin, _ := st.CreateUser(ctx, &store.User{Username: "root", Role: "admin"})
	req := httptest.NewRequest("PATCH", "/", strings.NewReader(`{"address":"deploy@other.lan"}`)).
		WithContext(chiParam(ctxAs(admin, "admin"), "id", strconv.FormatInt(id, 10)))
	rec := httptest.NewRecorder()
	srv.handleUpdateHost(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("editing an ssh host's address → %d, want 400", rec.Code)
	}
	if h, _ := st.HostByID(ctx, id); h.Address != "deploy@box.lan" {
		t.Errorf("SECURITY: an ssh host was repointed under its pinned key: %q", h.Address)
	}
}

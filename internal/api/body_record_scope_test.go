package api

import (
	"go/ast"
	"go/parser"
	"go/token"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/koduj-dev/docker-commander/internal/store"
)

// Record ids named in a request BODY escape the {id} sweep in
// record_scope_coverage_test.go: that one walks the router, and the router only
// knows path parameters. "Save as template" proved the gap — it took
// `fromProjectId` from the body, checked only that the project existed, and
// copied a production project's compose file and .env into a template the
// caller could then read (GHSA-2g43-4qpg-xf53).
//
// Two guards below. The first drives the route that leaked. The second is the
// class sweep: it parses this package's request structs and fails on any
// json field that names a record id without a decision here, so the next body
// id cannot be added without someone saying how its host is checked.

// bodyRecordDecision: json field name → why it is host-scoped (or why it needs
// no scope). Exercised ones point at the test that drives them.
var bodyRecordDecision = map[string]string{
	"fromProjectId": "resolved via loadProjectByID; driven by TestPentestSaveAsTemplate_* below",
	"projectId":     "backup jobs only: an admin-only prefix, and admins bypass host scope",
	"hostId":        "the host itself: authorized by requireHostAccess/requireSectionOnHost in each handler",
	"webhookId":     "a webhook is instance-wide; it names no host",
	"ruleId":        "an alert rule is instance-wide; it names no host",
	"userId":        "MCP admin (admin-only prefix); users carry no host",
	"clientId":      "OAuth client ids: own tokens or admin-only; a client names no host",
	"authorId":      "response-only field of a maintenance window; never read from a request",
	// Plural ids.
	"hostIds": "maintenance windows: checked in the handler (maintenanceWindowHostsAllowed); " +
		"MCP tokens: narrowing only, the live user check runs on every call; roles: admin-only",
	"projectIds": "recovery export: an admin-only prefix",
	"roleIds":    "user administration: an admin-only prefix",

	"containerIds": "response-only field of a bulk pull result; never read from a request",
}

// Singular and plural (`hostIds`). String ids named differently (`name`,
// `ref`) are out of reach of a naming rule; see the handler-level pentests.
var recordIDField = regexp.MustCompile(`^[a-z][A-Za-z]*(Id|ID|Ids|IDs)$`)

func TestEveryBodyRecordIDHasAScopeDecision(t *testing.T) {
	fset := token.NewFileSet()
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	found := map[string]bool{}
	parsed := 0
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		file, err := parser.ParseFile(fset, f, src, 0)
		if err != nil {
			t.Fatal(err)
		}
		parsed++
		ast.Inspect(file, func(n ast.Node) bool {
			st, ok := n.(*ast.StructType)
			if !ok {
				return true
			}
			for _, fld := range st.Fields.List {
				if fld.Tag == nil {
					continue
				}
				tag, _ := strconv.Unquote(fld.Tag.Value)
				name := strings.Split(reflect.StructTag(tag).Get("json"), ",")[0]
				if recordIDField.MatchString(name) {
					found[name] = true
				}
			}
			return true
		})
	}
	// Guards the guard: a parse that yields nothing would pass vacuously.
	if parsed < 20 || !found["fromProjectId"] {
		t.Fatalf("parsed %d files, found %v — the scan is no longer seeing the handlers", parsed, found)
	}
	var undecided []string
	for name := range found {
		if _, ok := bodyRecordDecision[name]; !ok {
			undecided = append(undecided, name)
		}
	}
	sort.Strings(undecided)
	if len(undecided) > 0 {
		t.Errorf(`SECURITY: request field(s) %v name a record id with no host-scope decision.

A record named in a body is authorized by the middleware against host 0, which
every grant satisfies. Resolve it through the record's own host (loadProjectByID
for projects) and drive it in a pentest, or add it to bodyRecordDecision with the
reason it carries no host.`, undecided)
	}
}

// PENTEST: "Save as template" from a project on a host the caller can't reach
// must look exactly like a missing project, and must copy nothing.
func TestPentestSaveAsTemplate_OutOfScopeProjectIsRefused(t *testing.T) {
	srv, ids, authenticate := recordRouteFixture(t)
	srv.cfg.DataDir = t.TempDir()
	prodID := ids["/api/projects/{id}"] // targets host 8; the caller holds host 7
	root := srv.projectRoot(prodID)
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".env"), []byte("DB_PASSWORD=prod-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	body := `{"name":"stolen","fromProjectId":` + strconv.FormatInt(prodID, 10) + `}`
	req := httptest.NewRequest("POST", "/api/project-templates", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	authenticate(req)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)

	// Templates apply to every host, so a host-scoped writer is refused up front
	// (403); the record check behind it answers 404 like a missing id. Either
	// way nothing may be copied.
	if rec.Code != http.StatusForbidden && rec.Code != http.StatusNotFound {
		t.Fatalf("SECURITY: save-as-template from an out-of-scope project → %d, want 403 or 404\nbody: %s",
			rec.Code, strings.TrimSpace(rec.Body.String()))
	}
	tpls, err := srv.store.ListProjectTemplates(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(tpls) != 0 {
		t.Fatalf("SECURITY: a template was created from an out-of-scope project: %+v", tpls)
	}
}

// The same route must keep working for a project the caller can reach — a guard
// that refuses everything would pass the pentest above.
func TestSaveAsTemplate_InScopeProjectStillWorks(t *testing.T) {
	srv, _, authenticate := recordRouteFixture(t)
	srv.cfg.DataDir = t.TempDir()
	widenFixtureRole(t, srv) // templates need write on every host
	id, err := srv.store.CreateProject(t.Context(), &store.Project{Name: "staging-api", Slug: "staging-api", HostID: 7})
	if err != nil {
		t.Fatal(err)
	}
	root := srv.projectRoot(id)
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "compose.yml"), []byte("services: {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	body := `{"name":"mine","fromProjectId":` + strconv.FormatInt(id, 10) + `}`
	req := httptest.NewRequest("POST", "/api/project-templates", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	authenticate(req)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("save-as-template from the caller's own project → %d: %s", rec.Code, strings.TrimSpace(rec.Body.String()))
	}
}

// The MCP side marks "a host we can't name" (a metrics series recorded without
// one) with math.MaxInt64 and relies on the REAL checkAccess to admit only an
// unscoped grant for it (GHSA-m23g-5jx3-jj3g). The MCP test uses a stand-in
// gate; this pins the property against the real one.
func TestCheckAccess_UnnamedHostNeedsAnUnscopedGrant(t *testing.T) {
	const unknownHost = math.MaxInt64
	srv, st, scoped := scopedFixture(t, "dashboard", 7)
	if err := srv.checkAccess(t.Context(), scoped, "dashboard", false, unknownHost); err == nil {
		t.Error("SECURITY: a host-scoped grant reached a host that has no row")
	}
	uid, err := st.CreateUser(t.Context(), &store.User{Username: "wide", Role: "user", Sections: []string{"dashboard"}})
	if err != nil {
		t.Fatal(err)
	}
	wide, _ := st.UserByID(t.Context(), uid)
	if err := srv.checkAccess(t.Context(), wide, "dashboard", false, unknownHost); err != nil {
		t.Errorf("an unscoped grant must reach it: %v", err)
	}
}

// PENTEST (GHSA-9cp3-6qrv-wpvq): adding a local row would redirect host 0,
// which is in everyone's scope. A host-scoped Hosts writer is refused up front
// (adding a host needs write on every host); a writer who holds every host,
// short of admin, must still get no local row.
func TestPentestCreateHost_LocalKindRefusedForScopedWriter(t *testing.T) {
	srv, _, authenticate := recordRouteFixture(t) // Hosts write on host 7 only
	createHosts(t, srv, authenticate, http.StatusForbidden)
	widenFixtureRole(t, srv)
	createHosts(t, srv, authenticate, http.StatusBadRequest)
}

// widenFixtureRole lifts recordRouteFixture's role from host 7 to every host.
func widenFixtureRole(t *testing.T, srv *Server) {
	t.Helper()
	roles, err := srv.store.ListRoles(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range roles {
		if r.Name == "Scoped" {
			if err := srv.store.UpdateRole(t.Context(), r.ID, r.Name, r.Description, r.Sections, nil); err != nil {
				t.Fatal(err)
			}
			return
		}
	}
	t.Fatal("fixture role not found")
}

func createHosts(t *testing.T, srv *Server, authenticate func(*http.Request), want int) {
	t.Helper()
	for _, kind := range []string{"local", ""} {
		body := `{"name":"aaa","kind":"` + kind + `","address":"tcp://10.255.255.9:2375"}`
		req := httptest.NewRequest("POST", "/api/hosts", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		authenticate(req)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != want {
			t.Errorf("SECURITY: creating a host of kind %q → %d, want %d (%s)", kind, rec.Code, want, strings.TrimSpace(rec.Body.String()))
		}
	}
	hosts, _ := srv.store.ListHosts(t.Context())
	for _, h := range hosts {
		if h.Kind == "local" || h.Name == "aaa" {
			t.Fatalf("SECURITY: a refused create left a row: %+v", h)
		}
	}
}

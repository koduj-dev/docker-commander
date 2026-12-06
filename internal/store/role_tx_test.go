package store

import (
	"context"
	"errors"
	"testing"
	"time"
)

// GHSA-q958-wv77-w8v9 (related): a role's sections and host scope used to be
// written in two commits. A failure — or a cancelled request — between them left
// the role with its NEW sections under its OLD scope; for an unscoped role gaining
// write sections scoped to one host, that meant write on every host, for good.
func TestUpdateRole_SectionsAndHostsAreOneTransaction(t *testing.T) {
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	ctx := context.Background()

	id, err := st.CreateRole(ctx, &Role{Name: "R", Sections: []RoleSection{{Section: "containers"}}})
	if err != nil {
		t.Fatal(err)
	}

	boom := errors.New("injected failure between sections and hosts")
	roleGrantsBetweenWrites = func() error { return boom }
	t.Cleanup(func() { roleGrantsBetweenWrites = nil })

	err = st.UpdateRole(ctx, id, "R2", "", []RoleSection{{Section: "containers", Write: true}}, []int64{5})
	if !errors.Is(err, boom) {
		t.Fatalf("UpdateRole err = %v, want the injected failure", err)
	}
	r, err := st.RoleByID(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if r.Name != "R" {
		t.Errorf("rename survived a failed update: %q", r.Name)
	}
	for _, s := range r.Sections {
		if s.Write {
			t.Errorf("SECURITY: write section survived a failed update while the scope stayed unscoped: %+v (hosts %v)", r.Sections, r.HostIDs)
		}
	}
	if len(r.HostIDs) != 0 {
		t.Errorf("host scope changed by a failed update: %v", r.HostIDs)
	}

	// And the happy path still applies both halves.
	roleGrantsBetweenWrites = nil
	if err := st.UpdateRole(ctx, id, "R2", "", []RoleSection{{Section: "containers", Write: true}}, []int64{5}); err != nil {
		t.Fatal(err)
	}
	r, _ = st.RoleByID(ctx, id)
	if r.Name != "R2" || len(r.Sections) != 1 || !r.Sections[0].Write || len(r.HostIDs) != 1 || r.HostIDs[0] != 5 {
		t.Errorf("update not applied: %+v", r)
	}
}

func TestCreateRole_FailureLeavesNoRole(t *testing.T) {
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	ctx := context.Background()
	roleGrantsBetweenWrites = func() error { return errors.New("boom") }
	t.Cleanup(func() { roleGrantsBetweenWrites = nil })
	if _, err := st.CreateRole(ctx, &Role{Name: "Half", Sections: []RoleSection{{Section: "containers", Write: true}}, HostIDs: []int64{5}}); err == nil {
		t.Fatal("expected the injected failure")
	}
	roles, err := st.ListRoles(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range roles {
		if r.Name == "Half" {
			t.Errorf("SECURITY: a half-created role exists, unscoped: %+v", r)
		}
	}
}

// Write reach is kept per host; read reach from another role must not leak in.
func TestEffectiveGrants_WriteReachIsSeparate(t *testing.T) {
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	ctx := context.Background()
	uid, _ := st.CreateUser(ctx, &User{Username: "u", Role: "user"})
	w, _ := st.CreateRole(ctx, &Role{Name: "W", Sections: []RoleSection{{Section: "containers", Write: true}}, HostIDs: []int64{7}})
	r, _ := st.CreateRole(ctx, &Role{Name: "Rd", Sections: []RoleSection{{Section: "containers"}}})
	if err := st.SetUserRoles(ctx, uid, []int64{w, r}); err != nil {
		t.Fatal(err)
	}
	u, _ := st.UserByID(ctx, uid)
	g, err := st.EffectiveGrants(ctx, u)
	if err != nil {
		t.Fatal(err)
	}
	c := g["containers"]
	if !c.AllHosts || !c.HasHost(9) {
		t.Errorf("read reach should be every host: %+v", c)
	}
	if c.WriteAllHosts || !c.CanWriteHost(7) || c.CanWriteHost(9) || !c.CanWriteHost(0) {
		t.Errorf("write reach wrong: %+v", c)
	}
	hosts, all, err := st.SectionHosts(ctx, u, "containers", true)
	if err != nil || all || !hosts[7] || hosts[9] {
		t.Errorf("SectionHosts(write) = %v all=%v err=%v", hosts, all, err)
	}
	if _, all, _ := st.SectionHosts(ctx, u, "containers", false); !all {
		t.Error("SectionHosts(read) should be every host")
	}
	if h, all, _ := st.SectionHosts(ctx, u, "alerts", false); all || len(h) != 0 {
		t.Error("a section not held must reach nothing")
	}
}

// Codex review 2026-12-06 #1: EffectiveGrants read a role's host scope and its
// sections in two queries. An UpdateRole committing between them paired the
// new write section with the old "every host" scope, so a role moving from
// read-everywhere to write-on-host-7 briefly granted write everywhere.
func TestEffectiveGrants_ConcurrentRoleUpdateIsNotMixed(t *testing.T) {
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	ctx := context.Background()

	roleID, err := st.CreateRole(ctx, &Role{Name: "R", Sections: []RoleSection{{Section: "containers"}}})
	if err != nil {
		t.Fatal(err)
	}
	uid, err := st.CreateUser(ctx, &User{Username: "u", Role: "user"})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetUserRoles(ctx, uid, []int64{roleID}); err != nil {
		t.Fatal(err)
	}
	u, err := st.UserByID(ctx, uid)
	if err != nil {
		t.Fatal(err)
	}

	done := make(chan error, 1)
	effectiveGrantsMidRead = func() {
		effectiveGrantsMidRead = nil
		go func() {
			done <- st.UpdateRole(ctx, roleID, "R", "", []RoleSection{{Section: "containers", Write: true}}, []int64{7})
		}()
		// Give the update every chance to commit mid-read. If the read is one
		// snapshot, the update waits for it and this just times out.
		select {
		case err := <-done:
			done <- err
		case <-time.After(300 * time.Millisecond):
		}
	}
	t.Cleanup(func() { effectiveGrantsMidRead = nil })

	grants, err := st.EffectiveGrants(ctx, u)
	if err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	g := grants["containers"]
	if g.WriteAllHosts {
		t.Fatalf("SECURITY: a concurrent role update yielded write on every host: %+v", g)
	}
	oldShape := !g.Write && g.AllHosts
	newShape := g.Write && g.WriteHosts[7] && !g.AllHosts
	if !oldShape && !newShape {
		t.Fatalf("grant is neither the old nor the new role: %+v", g)
	}
}

func TestParseHostList(t *testing.T) {
	if h, err := parseHostList(""); err != nil || h != nil {
		t.Errorf(`"" = %v, %v; want nil (unscoped)`, h, err)
	}
	if h, err := parseHostList("7,12"); err != nil || len(h) != 2 || h[0] != 7 || h[1] != 12 {
		t.Errorf(`"7,12" = %v, %v`, h, err)
	}
	if _, err := parseHostList("7,x"); err == nil {
		t.Error("a malformed id must be an error, not a silently unscoped role")
	}
}

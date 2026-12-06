package store

import (
	"context"
	"errors"
	"testing"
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

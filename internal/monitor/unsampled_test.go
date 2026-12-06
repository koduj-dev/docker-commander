package monitor

import (
	"testing"

	"github.com/koduj-dev/docker-commander/internal/store"
)

// #389: a container whose stats call failed this poll stays in the snapshot
// with Sampled=false and zeroed CPU/MEM. Read as 0, a `>` incident announced
// "back to normal" exactly when a pegged container's stats timed out, then
// fired afresh on the next good poll.
func TestUnsampledContainerDoesNotResolveACPUMemIncident(t *testing.T) {
	m, st, ctx := newAlertMonitor(t)
	id := addRule(t, st, ctx, "Memory", "warning", 5, "mem", 0)
	cs := busyContainer()
	m.ready(id, cs.ID)
	m.evalResourceRules(ctx, snapOf(cs), hostsOf(cs))
	if n := len(events(t, st, ctx)); n != 1 {
		t.Fatalf("setup: want the firing, got %d events", n)
	}

	failed := cs
	failed.Sampled, failed.MemPercent, failed.CPUPercent, failed.MemBytes = false, 0, 0, 0
	m.evalResourceRules(ctx, snapOf(failed), hostsOf(failed))

	evs := events(t, st, ctx)
	if len(evs) != 1 {
		t.Fatalf("a failed stats sample produced %d events (want only the original firing): %+v", len(evs), evs)
	}
	if states, _ := st.ListAlertStates(ctx); len(states) != 1 {
		t.Fatalf("the incident must stay open across a failed sample, got %d states", len(states))
	}

	// The next good poll continues the same incident — no new firing.
	m.evalResourceRules(ctx, snapOf(cs), hostsOf(cs))
	if n := len(events(t, st, ctx)); n != 1 {
		t.Errorf("the incident restarted after one failed sample: %d events", n)
	}
}

// #389: the same zero fired a `<` rule outright.
func TestUnsampledContainerDoesNotFireABelowRule(t *testing.T) {
	m, st, ctx := newAlertMonitor(t)
	id, err := st.CreateAlertRule(ctx, &store.AlertRule{
		Name: "Idle", Enabled: true, Type: "resource",
		Config:   `{"metric":"cpu","op":"<","threshold":1,"durationSec":30}`,
		Severity: "warning",
	})
	if err != nil {
		t.Fatal(err)
	}
	cs := busyContainer()
	cs.Sampled, cs.CPUPercent = false, 0
	m.ready(id, cs.ID)
	m.evalResourceRules(ctx, snapOf(cs), hostsOf(cs))
	if evs := events(t, st, ctx); len(evs) != 0 {
		t.Fatalf("an unsampled container fired a `<` rule: %+v", evs)
	}
	// And a measured 0 still does: the guard is about missing data, not zero.
	// (The gap restarted the duration clock; age it again for the measured run.)
	cs.Sampled = true
	m.ready(id, cs.ID)
	m.evalResourceRules(ctx, snapOf(cs), hostsOf(cs))
	if evs := events(t, st, ctx); len(evs) != 1 {
		t.Fatalf("a measured idle container should fire the `<` rule, got %d events", len(evs))
	}
}

// #389: a stopped follower whose goroutine finishes after a replacement started
// for the same key must not delete the replacement's entry — that made the next
// reconcile start a duplicate follower, and every log match alert twice.
func TestStoppedFollowerDoesNotForgetItsReplacement(t *testing.T) {
	m, _, _ := newAlertMonitor(t)
	old := &follower{cancel: func() {}}
	replacement := &follower{cancel: func() {}}
	m.logCancels["1:c1"] = replacement // old was stopped and replaced meanwhile
	m.forgetFollower("1:c1", old)      // the old goroutine's cleanup runs late
	if m.logCancels["1:c1"] != replacement {
		t.Fatal("the old follower's cleanup removed its replacement's entry")
	}
	m.forgetFollower("1:c1", replacement)
	if _, ok := m.logCancels["1:c1"]; ok {
		t.Error("a follower's own cleanup should remove its entry")
	}
}

// #389: a rule's duration counts observed readings over the threshold. A poll
// without a reading must restart the clock, so a gap of failed samples is not
// silently counted as "over".
func TestUnsampledPollRestartsTheDurationClock(t *testing.T) {
	m, st, ctx := newAlertMonitor(t)
	id := addRule(t, st, ctx, "Memory", "warning", 5, "mem", 0) // durationSec 30
	cs := busyContainer()
	m.ready(id, cs.ID) // over the threshold for an hour already

	failed := cs
	failed.Sampled, failed.MemPercent = false, 0
	m.evalResourceRules(ctx, snapOf(failed), hostsOf(failed))

	// One good reading after the gap: the 30 s have not been observed yet.
	m.evalResourceRules(ctx, snapOf(cs), hostsOf(cs))
	if evs := events(t, st, ctx); len(evs) != 0 {
		t.Fatalf("fired on the first reading after a gap, counting the gap as over: %+v", evs)
	}
}

// #389: keeping the open incident's clock across a gap is for THAT rule only.
// A critical rule over the same metric must still restart, or a gap of failed
// samples counts towards its escalation.
func TestGapRestartsTheEscalatingRulesClock(t *testing.T) {
	m, st, ctx := newAlertMonitor(t)
	warn := addRule(t, st, ctx, "Mem warn", "warning", 5, "mem", 0)
	crit := addRule(t, st, ctx, "Mem crit", "critical", 50, "mem", 0)
	cs := busyContainer() // MEM 60 %: over both
	m.ready(warn, cs.ID)
	// Only the warning has served its duration: the warning incident opens.
	m.evalResourceRules(ctx, snapOf(cs), hostsOf(cs))
	if evs := events(t, st, ctx); len(evs) != 1 || evs[0].Severity != "warning" {
		t.Fatalf("setup: want one warning firing, got %+v", evs)
	}
	m.ready(crit, cs.ID) // the critical rule's clock is now old too

	failed := cs
	failed.Sampled, failed.MemPercent = false, 0
	m.evalResourceRules(ctx, snapOf(failed), hostsOf(failed))

	m.evalResourceRules(ctx, snapOf(cs), hostsOf(cs))
	for _, e := range events(t, st, ctx) {
		if e.Kind == store.KindEscalated {
			t.Fatalf("escalated on the first reading after a gap, counting the gap towards the critical rule: %+v", e)
		}
	}
	if states, _ := st.ListAlertStates(ctx); len(states) != 1 || states[0].Severity != "warning" {
		t.Errorf("the warning incident should stay open as it was: %+v", states)
	}
}

// A poll whose container listing failed has no reading for any container on
// that host — they are missing from the snapshot altogether, not present with
// a failed sample. That gap must restart the duration clock too, or the first
// good poll after an outage fires at once.
func TestFailedContainerListRestartsTheDurationClock(t *testing.T) {
	m, st, ctx := newAlertMonitor(t)
	id := addRule(t, st, ctx, "Memory", "warning", 5, "mem", 0) // durationSec 30
	cs := busyContainer()
	m.ready(id, cs.ID) // over the threshold for an hour already

	m.evalResourceRules(ctx, map[string]ContainerStat{}, map[int64]bool{}) // listing failed

	m.evalResourceRules(ctx, snapOf(cs), hostsOf(cs))
	if evs := events(t, st, ctx); len(evs) != 0 {
		t.Fatalf("fired on the first reading after the host was unobserved: %+v", evs)
	}
}

// The open incident's own clock survives the outage: the next good poll keeps
// the incident as it is, with no resolve and no second firing.
func TestFailedContainerListKeepsTheOpenIncident(t *testing.T) {
	m, st, ctx := newAlertMonitor(t)
	id := addRule(t, st, ctx, "Memory", "warning", 5, "mem", 0)
	cs := busyContainer()
	m.ready(id, cs.ID)
	m.evalResourceRules(ctx, snapOf(cs), hostsOf(cs))
	if evs := events(t, st, ctx); len(evs) != 1 {
		t.Fatalf("setup: want one firing, got %+v", evs)
	}

	m.evalResourceRules(ctx, map[string]ContainerStat{}, map[int64]bool{})
	m.evalResourceRules(ctx, snapOf(cs), hostsOf(cs))

	if evs := events(t, st, ctx); len(evs) != 1 {
		t.Fatalf("an outage must neither resolve nor re-fire the open incident: %+v", evs)
	}
	if states, _ := st.ListAlertStates(ctx); len(states) != 1 {
		t.Fatalf("the incident should still be open: %+v", states)
	}
}

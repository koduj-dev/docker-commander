package api

import (
	"testing"
	"time"

	"github.com/koduj-dev/docker-commander/internal/monitor"
	"github.com/koduj-dev/docker-commander/internal/store"
)

// The host list says why a quarantined host is never connected to, and never
// carries TLS key material.
func TestHostView(t *testing.T) {
	h := store.Host{ID: 3, Name: "tls", Kind: "tcp", Address: "tcp://10.0.0.5:2376",
		TLSKey: "-----BEGIN PRIVATE KEY-----", Disabled: true, Quarantine: "needs its certificates"}
	row := hostView(h, monitor.HostHealth{}, false)
	if row["quarantine"] != "needs its certificates" {
		t.Errorf("quarantine = %v, want the reason", row["quarantine"])
	}
	for k, v := range row {
		if s, ok := v.(string); ok && s == h.TLSKey {
			t.Fatalf("SECURITY: the host view carries the TLS key under %q", k)
		}
	}
	if row["reachable"] != true {
		t.Errorf("an unprobed host reads reachable, got %v", row["reachable"])
	}

	h.Quarantine = ""
	since := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	row = hostView(h, monitor.HostHealth{Reachable: false, Since: since}, true)
	if _, ok := row["quarantine"]; ok {
		t.Error("a host that is not quarantined must not carry the field")
	}
	if row["reachable"] != false || row["unreachableSince"] != since.Format(time.RFC3339) {
		t.Errorf("health not applied: %v", row)
	}
}

// A legacy tcp/local address may hold a user and password, and non-admin
// readers see the host list: it is redacted there. An ssh address's user is
// the login name and stays.
func TestHostView_RedactsLegacyCredentials(t *testing.T) {
	row := hostView(store.Host{Kind: "tcp", Address: "tcp://deploy:hunter2@10.0.0.5:2375"}, monitor.HostHealth{}, false)
	if row["address"] != "tcp://10.0.0.5:2375" {
		t.Errorf("SECURITY: tcp address shown as %v", row["address"])
	}
	// A query or fragment may carry a token: left out, with a marker.
	row = hostView(store.Host{Kind: "tcp", Address: "tcp://10.0.0.5:2375/base?token=tok123#tok456"}, monitor.HostHealth{}, false)
	if row["address"] != "tcp://10.0.0.5:2375/base?…" {
		t.Errorf("SECURITY: tcp address with a query shown as %v", row["address"])
	}
	row = hostView(store.Host{Kind: "ssh", Address: "deploy@box.lan"}, monitor.HostHealth{}, false)
	if row["address"] != "deploy@box.lan" {
		t.Errorf("ssh address shown as %v, want the login kept", row["address"])
	}
}

// addressRedacted tells the client the shown address isn't the stored one —
// also when nothing in it says so (a dropped user@), so the Edit connection
// form doesn't take it for the real address.
func TestHostView_FlagsARedactedAddress(t *testing.T) {
	cases := []struct {
		kind, addr string
		want       bool
	}{
		{"tcp", "tcp://deploy:hunter2@docker.example:2376", true},
		{"tcp", "tcp://deploy@docker.example:2376", true},
		{"tcp", "tcp://docker.example:2376?token=tok", true},
		{"local", "unix://u:p@/var/run/docker.sock", true},
		{"tcp", "tcp://docker.example:2376", false},
		{"local", "", false},
		{"ssh", "deploy@box.lan", false},
	}
	for _, c := range cases {
		row := hostView(store.Host{Kind: c.kind, Address: c.addr}, monitor.HostHealth{}, false)
		if row["addressRedacted"] != c.want {
			t.Errorf("%s %q: addressRedacted = %v, want %v", c.kind, c.addr, row["addressRedacted"], c.want)
		}
	}
}

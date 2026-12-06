package docker

import (
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/moby/moby/client"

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

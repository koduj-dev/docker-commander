package docker

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"testing"

	"github.com/moby/moby/client"
)

// PENTEST (GHSA-7jmp-rrpg-9372): browsing a volume is a read — a Viewer may do
// it — so it must never CREATE the volume it was asked about. Docker creates a
// missing named volume for a TypeVolume mount, which made "list files of
// anything123" a way for a read-only account to create persistent volumes.
func TestPentestVolumeBrowse_MissingVolumeIsNotCreated(t *testing.T) {
	m, ctx := newManager(t)
	cli, err := m.Client(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	name := "dctest-novol-" + hex.EncodeToString(b)
	// Clean up what the ATTACK would produce if the guard failed: the volume
	// and its helper container — the fixture itself creates neither.
	t.Cleanup(func() {
		hs, _ := cli.ContainerList(ctx, client.ContainerListOptions{
			All: true, Filters: make(client.Filters).Add("label", volfsLabel+"="+name),
		})
		for _, h := range hs.Items {
			_, _ = cli.ContainerRemove(ctx, h.ID, client.ContainerRemoveOptions{Force: true})
		}
		_, _ = cli.VolumeRemove(ctx, name, client.VolumeRemoveOptions{Force: true})
	})

	_, err = m.VolumeListPath(ctx, 0, name, "/")
	if !errors.Is(err, ErrVolumeNotFound) {
		t.Errorf("listing a missing volume: err = %v, want ErrVolumeNotFound", err)
	}
	if _, err := cli.VolumeInspect(ctx, name, client.VolumeInspectOptions{}); err == nil {
		t.Fatalf("SECURITY: browsing a missing volume created %q", name)
	}
}

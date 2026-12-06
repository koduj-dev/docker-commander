package docker

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/koduj-dev/docker-commander/internal/store"
	"github.com/moby/moby/client"
)

// newManager builds a Manager backed by an in-memory store with a local host,
// skipping the test if no Docker daemon is reachable.
//
// When DC_COMPAT_DOCKER names a daemon (e.g. tcp://127.0.0.1:12375), the suite
// runs against THAT daemon instead of the local one. That is how the version
// matrix works: the workflow points it at a pinned docker:NN-dind and this whole
// file — the app's real Docker surface — becomes the compatibility test for that
// Engine release. No test needed changing: the pinned daemon is registered as
// the local row (with its address), and host id 0 resolves to that row.
func newManager(t *testing.T) (*Manager, context.Context) {
	t.Helper()
	if testing.Short() {
		t.Skip("docker integration test; skipped under -short")
	}
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	ctx := context.Background()
	if addr := os.Getenv("DC_COMPAT_DOCKER"); addr != "" {
		// The suite addresses the daemon as host 0, which means "the local
		// row" and never falls back to another host (GHSA-9cp3-6qrv-wpvq). So
		// the pinned daemon IS the local row here: a local host honours an
		// explicit address (buildClient → client.WithHost).
		if hostKindFor(addr) == "ssh" {
			t.Fatal("DC_COMPAT_DOCKER: ssh:// is not supported; host 0 is the local row, use tcp:// or unix://")
		}
		if _, err := st.CreateHost(ctx, &store.Host{
			Name: "compat", Kind: "local", Address: addr,
		}); err != nil {
			t.Fatal(err)
		}
	} else if err := st.EnsureLocalHost(ctx); err != nil {
		t.Fatal(err)
	}
	m := NewManager(st)
	t.Cleanup(m.Close)
	if _, err := m.SystemInfo(ctx, 0); err != nil {
		t.Skipf("docker daemon not available: %v", err)
	}
	return m, ctx
}

// hostKindFor maps a daemon address to the store's host kind.
func hostKindFor(addr string) string {
	switch {
	case strings.HasPrefix(addr, "ssh://"):
		return "ssh"
	case strings.HasPrefix(addr, "tcp://"), strings.HasPrefix(addr, "http://"), strings.HasPrefix(addr, "https://"):
		return "tcp"
	default:
		return "local"
	}
}

const testImage = "alpine:latest"

// ensureImage makes sure alpine is present (pulling it exercises PullImage).
func ensureImage(ctx context.Context, t *testing.T, m *Manager) {
	t.Helper()
	imgs, _ := m.ListImages(ctx, 0)
	for _, im := range imgs {
		for _, tag := range im.RepoTags {
			if tag == testImage {
				return
			}
		}
	}
	if err := m.PullImage(ctx, 0, testImage, func(PullProgress) {}); err != nil {
		t.Skipf("cannot pull %s: %v", testImage, err)
	}
}

// rawClient returns the underlying client for cleanup ops the Manager doesn't expose.
func rmContainer(ctx context.Context, t *testing.T, m *Manager, id string) {
	cli, err := m.Client(ctx, 0)
	if err != nil {
		return
	}
	_, _ = cli.ContainerRemove(ctx, id, client.ContainerRemoveOptions{Force: true})
}

// freeName force-removes any container already holding a fixed test name.
//
// t.Cleanup does not run when a test binary dies on a `-timeout` panic or a
// Ctrl-C, so one killed run leaves containers behind and every later run fails
// on "name is already in use" — a fixture artefact that reads exactly like a
// real incompatibility when the daemon under test is a throwaway dind. Making
// the fixture self-healing is cheaper than diagnosing that twice.
func freeName(ctx context.Context, m *Manager, name string) {
	cli, err := m.Client(ctx, 0)
	if err != nil {
		return
	}
	_, _ = cli.ContainerRemove(ctx, name, client.ContainerRemoveOptions{Force: true})
}

func startTestContainer(ctx context.Context, t *testing.T, m *Manager, name string) string {
	t.Helper()
	ensureImage(ctx, t, m)
	freeName(ctx, m, name)
	id, err := m.CreateContainer(ctx, 0, CreateSpec{
		Image: testImage, Name: name, Cmd: []string{"sleep", "300"},
		Env: []string{"FOO=bar"}, Start: true,
	})
	if err != nil {
		t.Fatalf("CreateContainer: %v", err)
	}
	t.Cleanup(func() { rmContainer(ctx, t, m, id) })
	return id
}

func TestIntegrationSystemAndLists(t *testing.T) {
	m, ctx := newManager(t)

	if info, err := m.SystemInfo(ctx, 0); err != nil || info.ServerVersion == "" {
		t.Errorf("SystemInfo: %+v err=%v", info, err)
	} else if info.OSType == "" || info.KernelVersion == "" || info.StorageDriver == "" {
		t.Errorf("SystemInfo host detail fields should be populated: %+v", info)
	}
	if _, err := m.DiskUsage(ctx, 0); err != nil {
		t.Errorf("DiskUsage: %v", err)
	}
	if _, err := m.ListContainers(ctx, 0); err != nil {
		t.Errorf("ListContainers: %v", err)
	}
	if _, err := m.ListImages(ctx, 0); err != nil {
		t.Errorf("ListImages: %v", err)
	}
	if _, err := m.ListNetworks(ctx, 0); err != nil {
		t.Errorf("ListNetworks: %v", err)
	}
	if _, err := m.Topology(ctx, 0); err != nil {
		t.Errorf("Topology: %v", err)
	}
}

func TestIntegrationContainerLifecycle(t *testing.T) {
	m, ctx := newManager(t)
	id := startTestContainer(ctx, t, m, "dctest_life")

	d, err := m.InspectContainer(ctx, 0, id)
	if err != nil || d.State != "running" {
		t.Fatalf("InspectContainer: %+v err=%v", d, err)
	}
	if _, err := m.SampleStats(ctx, 0, id); err != nil {
		t.Errorf("SampleStats: %v", err)
	}
	if _, err := m.ContainerDiff(ctx, 0, id); err != nil {
		t.Errorf("ContainerDiff: %v", err)
	}
	if top, err := m.ContainerTop(ctx, 0, id); err != nil || len(top.Titles) == 0 {
		t.Errorf("ContainerTop: %+v err=%v", top, err)
	}
	if _, err := m.InspectRaw(ctx, 0, "container", id); err != nil {
		t.Errorf("InspectRaw container: %v", err)
	}

	// files: list /, upload to /tmp, read back, delete
	if entries, err := m.ListPath(ctx, 0, id, "/"); err != nil || len(entries) == 0 {
		t.Errorf("ListPath /: %d err=%v", len(entries), err)
	}
	tarBuf := makeTar(t, "hello.txt", []byte("hi"))
	if err := m.CopyTo(ctx, 0, id, "/tmp", tarBuf); err != nil {
		t.Errorf("CopyTo: %v", err)
	}
	rc, _, err := m.CopyFrom(ctx, 0, id, "/tmp/hello.txt")
	if err != nil {
		t.Errorf("CopyFrom: %v", err)
	} else {
		rc.Close()
	}
	if err := m.DeletePath(ctx, 0, id, "/tmp/hello.txt"); err != nil {
		t.Errorf("DeletePath: %v", err)
	}

	// rename + update limits + commit
	freeName(ctx, m, "dctest_life2")
	if err := m.RenameContainer(ctx, 0, id, "dctest_life2"); err != nil {
		t.Errorf("RenameContainer: %v", err)
	}
	if err := m.UpdateContainer(ctx, 0, id, 64*1024*1024, 0, "on-failure"); err != nil {
		t.Errorf("UpdateContainer: %v", err)
	}
	imgID, err := m.CommitContainer(ctx, 0, id, "dctest-commit:1", "snapshot")
	if err != nil || imgID == "" {
		t.Errorf("CommitContainer: %q err=%v", imgID, err)
	} else {
		t.Cleanup(func() { _, _ = m.RemoveImage(ctx, 0, "dctest-commit:1", true) })
	}

	// export filesystem
	if rc, err := m.ExportContainer(ctx, 0, id); err != nil {
		t.Errorf("ExportContainer: %v", err)
	} else {
		_, _ = io.Copy(io.Discard, rc)
		rc.Close()
	}

	// lifecycle actions
	for _, a := range []string{"pause", "unpause", "restart", "stop", "start", "kill"} {
		if err := m.ContainerAction(ctx, 0, id, a); err != nil {
			t.Errorf("ContainerAction %s: %v", a, err)
		}
	}
	if err := m.ContainerAction(ctx, 0, id, "bogus"); err != ErrUnknownAction {
		t.Errorf("unknown action should be ErrUnknownAction, got %v", err)
	}
}

// TestIntegrationBulkContainerAction exercises BulkContainerAction against
// real containers: an all-success batch, then a batch mixing a real container
// with a bogus id so one result succeeds and one fails — proving each
// container gets its own outcome rather than the batch failing as a whole.
func TestIntegrationBulkContainerAction(t *testing.T) {
	m, ctx := newManager(t)
	id1 := startTestContainer(ctx, t, m, "dctest_bulk1")
	id2 := startTestContainer(ctx, t, m, "dctest_bulk2")

	results, err := m.BulkContainerAction(ctx, 0, []string{id1, id2}, "restart")
	if err != nil {
		t.Fatalf("BulkContainerAction: %v", err)
	}
	if len(results) != 2 {
		t.Fatalf("want 2 results, got %d", len(results))
	}
	for _, r := range results {
		if !r.OK || r.Error != "" {
			t.Errorf("expected success restarting %s, got %+v", r.ID, r)
		}
	}

	// Partial failure: id1 is real and running, the second id names nothing.
	mixed, err := m.BulkContainerAction(ctx, 0, []string{id1, "dctest-bulk-does-not-exist"}, "stop")
	if err != nil {
		t.Fatalf("BulkContainerAction: %v", err)
	}
	if len(mixed) != 2 {
		t.Fatalf("want 2 results, got %d", len(mixed))
	}
	if mixed[0].ID != id1 || !mixed[0].OK || mixed[0].Error != "" {
		t.Errorf("expected %s to stop cleanly, got %+v", id1, mixed[0])
	}
	if mixed[1].ID != "dctest-bulk-does-not-exist" || mixed[1].OK || mixed[1].Error == "" {
		t.Errorf("expected the bogus id to fail with an error message, got %+v", mixed[1])
	}
	// Restore id1 for other tests / cleanup expecting a running container.
	_ = m.ContainerAction(ctx, 0, id1, "start")

	// A duplicate id must be refused outright, naming the duplicate, and must
	// act on NOTHING — not even once. Proven against the real daemon: if the
	// guard were absent this would fire two concurrent restarts at the same
	// running container.
	dupResults, dupErr := m.BulkContainerAction(ctx, 0, []string{id1, id1}, "restart")
	if dupErr == nil {
		t.Fatal("a batch naming the same container twice should be refused")
	}
	if !strings.Contains(dupErr.Error(), id1) {
		t.Errorf("the refusal should name the duplicate id %s: %v", id1, dupErr)
	}
	if dupResults != nil {
		t.Errorf("a refused duplicate batch must produce no results: got %+v", dupResults)
	}
}

func TestIntegrationImagesTransfer(t *testing.T) {
	m, ctx := newManager(t)
	ensureImage(ctx, t, m)

	if err := m.TagImage(ctx, 0, testImage, "dctest-xfer:1"); err != nil {
		t.Fatalf("TagImage: %v", err)
	}
	// history + inspect
	if h, err := m.ImageHistory(ctx, 0, "dctest-xfer:1"); err != nil || len(h) == 0 {
		t.Errorf("ImageHistory: %d err=%v", len(h), err)
	}
	if _, err := m.InspectRaw(ctx, 0, "image", "dctest-xfer:1"); err != nil {
		t.Errorf("InspectRaw image: %v", err)
	}

	// save → remove → load round trip
	rc, err := m.SaveImage(ctx, 0, []string{"dctest-xfer:1"})
	if err != nil {
		t.Fatalf("SaveImage: %v", err)
	}
	var tar bytes.Buffer
	_, _ = io.Copy(&tar, rc)
	rc.Close()
	if tar.Len() == 0 {
		t.Fatal("SaveImage produced empty tar")
	}
	if _, err := m.RemoveImage(ctx, 0, "dctest-xfer:1", true); err != nil {
		t.Errorf("RemoveImage: %v", err)
	}
	if out, err := m.LoadImage(ctx, 0, &tar); err != nil || !strings.Contains(out, "dctest-xfer") {
		t.Errorf("LoadImage: %q err=%v", out, err)
	}
	t.Cleanup(func() { _, _ = m.RemoveImage(ctx, 0, "dctest-xfer:1", true) })
	// NOTE: PruneImages is host-global (removes EVERY dangling image), so it's
	// deliberately not run here — it would wipe the developer's images. Cover it
	// by hand on a throwaway host.
}

func TestIntegrationVolumes(t *testing.T) {
	m, ctx := newManager(t)
	name := "dctest_vol"
	if _, err := m.CreateVolume(ctx, 0, name, "local", map[string]string{"k": "v"}); err != nil {
		t.Fatalf("CreateVolume: %v", err)
	}
	t.Cleanup(func() { _ = m.RemoveVolume(ctx, 0, name, true) })

	vols, err := m.ListVolumes(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, v := range vols {
		if v.Name == name {
			found = true
		}
	}
	if !found {
		t.Error("created volume not listed")
	}
	if _, err := m.InspectRaw(ctx, 0, "volume", name); err != nil {
		t.Errorf("InspectRaw volume: %v", err)
	}
	if err := m.RemoveVolume(ctx, 0, name, false); err != nil {
		t.Errorf("RemoveVolume: %v", err)
	}
	// NOTE: PruneVolumes is host-global (removes EVERY unused volume), so it's
	// deliberately not run here — it would wipe the developer's volumes (and
	// their data). Cover it by hand on a throwaway host.
}

func TestIntegrationNetworkRemove(t *testing.T) {
	m, ctx := newManager(t)
	cli, err := m.Client(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := cli.NetworkCreate(ctx, "dctest_net", client.NetworkCreateOptions{})
	if err != nil {
		t.Fatalf("NetworkCreate: %v", err)
	}
	t.Cleanup(func() { _, _ = cli.NetworkRemove(ctx, resp.ID, client.NetworkRemoveOptions{}) })
	if err := m.RemoveNetwork(ctx, 0, resp.ID); err != nil {
		t.Errorf("RemoveNetwork: %v", err)
	}
	// removing a predefined network is refused
	if err := m.RemoveNetwork(ctx, 0, "bridge"); err == nil {
		t.Error("removing 'bridge' should fail")
	}
}

func TestIntegrationNetworkLifecycle(t *testing.T) {
	m, ctx := newManager(t)
	cli, err := m.Client(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}

	id, err := m.CreateNetwork(ctx, 0, NetworkCreateRequest{Name: "dctest_netlife", Driver: "bridge", Subnet: "172.31.99.0/24"})
	if err != nil {
		t.Fatalf("CreateNetwork: %v", err)
	}
	t.Cleanup(func() { _, _ = cli.NetworkRemove(ctx, id, client.NetworkRemoveOptions{}) })

	cid := startTestContainer(ctx, t, m, "dctest_netlife_c")
	if err := m.ConnectNetwork(ctx, 0, id, cid); err != nil {
		t.Fatalf("ConnectNetwork: %v", err)
	}
	if err := m.DisconnectNetwork(ctx, 0, id, cid, false); err != nil {
		t.Errorf("DisconnectNetwork: %v", err)
	}
	if err := m.RemoveNetwork(ctx, 0, id); err != nil {
		t.Errorf("RemoveNetwork: %v", err)
	}
	// NOTE: PruneNetworks is deliberately NOT exercised here — `docker network
	// prune` is host-global (it removes EVERY unused network, not just test
	// ones), so running it against the developer's real daemon would wipe their
	// networks. It's a thin SDK wrapper; cover it by hand on a throwaway host.
}

func TestIntegrationLogsAndEvents(t *testing.T) {
	m, ctx := newManager(t)
	id := startTestContainer(ctx, t, m, "dctest_logs")

	// StreamLogs: tail a bit; bounded by a short context.
	lctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	_ = m.StreamLogs(lctx, 0, id, true, "10", func(LogLine) {})

	// StreamEvents: trigger an action and expect at least one event. The trigger
	// runs in a goroutine (and uses the instant `kill`, not a stop that waits) so
	// the watch window isn't consumed by a blocking action call.
	ectx, ecancel := context.WithTimeout(ctx, 6*time.Second)
	defer ecancel()
	got := make(chan struct{}, 1)
	go func() {
		_ = m.StreamEvents(ectx, 0, func(EventMsg) {
			select {
			case got <- struct{}{}:
			default:
			}
		})
	}()
	go func() {
		time.Sleep(400 * time.Millisecond)
		_ = m.ContainerAction(ctx, 0, id, "kill")
	}()
	select {
	case <-got:
	case <-ectx.Done():
		t.Error("expected at least one docker event")
	}
}

func TestIntegrationProbePorts(t *testing.T) {
	m, ctx := newManager(t)
	ensureImage(ctx, t, m) // alpine is already present — no extra pull
	freeName(ctx, m, "dctest_probe")
	id, err := m.CreateContainer(ctx, 0, CreateSpec{
		Image: testImage, Name: "dctest_probe", Cmd: []string{"sleep", "300"}, Start: true,
		Ports: []PortSpec{{ContainerPort: "80", HostPort: "0"}}, // published; nothing listens
	})
	if err != nil {
		t.Fatalf("CreateContainer: %v", err)
	}
	t.Cleanup(func() { rmContainer(ctx, t, m, id) })

	// Host-wide scan: the published port appears (closed, since nothing listens).
	host, err := m.ProbeHostPorts(ctx, 0)
	if err != nil {
		t.Fatalf("ProbeHostPorts: %v", err)
	}
	var found bool
	for _, p := range host {
		if p.ContainerID == id && p.PublicPort != 0 {
			found = true
			if p.GuessByPort != "HTTP" { // container port 80
				t.Errorf("passive guess for :80 should be HTTP: %+v", p)
			}
		}
	}
	if !found {
		t.Errorf("host scan should include the published port: %+v", host)
	}

	// Per-container probe returns the same port.
	if c, err := m.ProbeContainerPorts(ctx, 0, id); err != nil || len(c) == 0 {
		t.Errorf("ProbeContainerPorts: %v %+v", err, c)
	}
}

func TestIntegrationResourceOverview(t *testing.T) {
	m, ctx := newManager(t)
	id := startTestContainer(ctx, t, m, "dctest_overview")

	ov, err := m.ResourceOverview(ctx, 0)
	if err != nil {
		t.Fatalf("ResourceOverview: %v", err)
	}
	if ov.CPUs <= 0 || ov.MemTotal <= 0 {
		t.Errorf("host totals should be populated: cpus=%d mem=%d", ov.CPUs, ov.MemTotal)
	}
	var found bool
	for _, c := range ov.Containers {
		if c.ID == id {
			found = true
			if c.CPUPercent < 0 || c.CPUPercent > 100 || c.MemPercent < 0 || c.MemPercent > 100 {
				t.Errorf("shares must be 0..100%%: %+v", c)
			}
		}
	}
	if !found {
		t.Errorf("the running container %s should appear in the overview", id[:12])
	}
}

func TestIntegrationExecAndStats(t *testing.T) {
	m, ctx := newManager(t)
	id := startTestContainer(ctx, t, m, "dctest_exec")

	// Exec a command over a TTY, write to stdin, read merged output.
	sess, err := m.ExecAttach(ctx, 0, id, []string{"sh", "-c", "echo hello-exec"}, 80, 24)
	if err != nil {
		t.Fatalf("ExecAttach: %v", err)
	}
	if sess.Conn() == nil {
		t.Error("Conn() should expose the hijacked connection")
	}
	_ = sess.Resize(ctx, 100, 30)
	_, _ = sess.Write([]byte("\n"))
	_ = sess.Conn().SetReadDeadline(time.Now().Add(3 * time.Second))
	buf := make([]byte, 4096)
	n, _ := sess.Read(buf)
	if !strings.Contains(string(buf[:n]), "hello-exec") {
		t.Errorf("exec output missing, got %q", buf[:n])
	}
	sess.Close()

	// Stream one stats sample, then cancel.
	sctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	got := make(chan struct{}, 1)
	_ = m.StreamStats(sctx, 0, id, func(StatsSample) {
		select {
		case got <- struct{}{}:
			cancel()
		default:
		}
	})
	select {
	case <-got:
	default:
		t.Error("expected at least one stats sample")
	}
}

func TestIntegrationBuildImage(t *testing.T) {
	m, ctx := newManager(t)
	ensureImage(ctx, t, m)

	// Minimal build context: a Dockerfile that just adds a label (no RUN, so it
	// needs nothing beyond the base image already pulled by ensureImage).
	dockerfile := "FROM " + testImage + "\nLABEL dctest=1\n"
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	if err := tw.WriteHeader(&tar.Header{Name: "Dockerfile", Mode: 0o644, Size: int64(len(dockerfile))}); err != nil {
		t.Fatal(err)
	}
	tw.Write([]byte(dockerfile))
	tw.Close()

	var sawMsg bool
	err := m.BuildImage(ctx, 0, &buf, BuildOptions{Tags: []string{"dctest/built:latest"}}, func(BuildMessage) { sawMsg = true })
	if err != nil {
		t.Fatalf("BuildImage: %v", err)
	}
	if !sawMsg {
		t.Error("expected at least one build message")
	}
	t.Cleanup(func() { _, _ = m.RemoveImage(ctx, 0, "dctest/built:latest", true) })
}

func TestIntegrationImportAndRegistryLogin(t *testing.T) {
	m, ctx := newManager(t)
	id := startTestContainer(ctx, t, m, "dctest_import")

	// Export the container's filesystem and re-import it as a fresh image.
	rc, err := m.ExportContainer(ctx, 0, id)
	if err != nil {
		t.Fatalf("ExportContainer: %v", err)
	}
	defer rc.Close()
	imgID, err := m.ImportImage(ctx, 0, rc, "dctest/imported:latest")
	if err != nil {
		t.Fatalf("ImportImage: %v", err)
	}
	if imgID == "" {
		t.Error("ImportImage returned empty id")
	}
	t.Cleanup(func() { _, _ = m.RemoveImage(ctx, 0, "dctest/imported:latest", true) })

	// RegistryLogin with bogus credentials must fail (covers the auth path
	// without needing a real registry).
	err = m.RegistryLogin(ctx, 0, store.RegistryAuth{Address: "registry.invalid.example", Username: "u", Password: "p"})
	if err == nil {
		t.Error("login to a bogus registry should fail")
	}
}

// makeTar builds a one-file tar archive for CopyTo.
func makeTar(t *testing.T, name string, data []byte) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(data))}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(data); err != nil {
		t.Fatal(err)
	}
	tw.Close()
	return &buf
}

// InspectRaw promises the daemon's own JSON, field for field — not a re-marshal
// of an SDK struct — so each kind must return a real document naming the very
// object that was asked for. "The call did not error" (all the per-kind checks
// above assert) would pass for an empty body or another object's JSON.
func TestIntegrationInspectRawReturnsTheDaemonsDocument(t *testing.T) {
	m, ctx := newManager(t)
	ensureImage(ctx, t, m)

	cid := startTestContainer(ctx, t, m, "dctest_rawinspect")
	const vol = "dctest_rawinspect_vol"
	_ = m.RemoveVolume(ctx, 0, vol, true) // leftover from a killed run (t.Cleanup never ran)
	if _, err := m.CreateVolume(ctx, 0, vol, "local", nil); err != nil {
		t.Fatalf("CreateVolume: %v", err)
	}
	t.Cleanup(func() { _ = m.RemoveVolume(ctx, 0, vol, true) })
	cli, err := m.Client(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	const netName = "dctest_rawinspect_net"
	_, _ = cli.NetworkRemove(ctx, netName, client.NetworkRemoveOptions{}) // same: stale from a killed run
	netID, err := m.CreateNetwork(ctx, 0, NetworkCreateRequest{Name: netName, Driver: "bridge"})
	if err != nil {
		t.Fatalf("CreateNetwork: %v", err)
	}
	t.Cleanup(func() { _, _ = cli.NetworkRemove(ctx, netID, client.NetworkRemoveOptions{}) })

	for _, tc := range []struct {
		kind, ref, field, want string
	}{
		{"container", cid, "Id", cid},
		{"image", testImage, "Id", ""}, // any sha256:… id; see below
		{"volume", vol, "Name", vol},
		{"network", netID, "Name", netName},
	} {
		raw, err := m.InspectRaw(ctx, 0, tc.kind, tc.ref)
		if err != nil {
			t.Errorf("InspectRaw %s: %v", tc.kind, err)
			continue
		}
		var doc map[string]any
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Errorf("InspectRaw %s is not a JSON object (%v): %.120s", tc.kind, err, raw)
			continue
		}
		got, _ := doc[tc.field].(string)
		switch {
		case tc.want != "" && got != tc.want:
			t.Errorf("InspectRaw %s: %s = %q, want %q", tc.kind, tc.field, got, tc.want)
		case tc.want == "" && !strings.HasPrefix(got, "sha256:"):
			t.Errorf("InspectRaw %s: %s = %q, want an image id", tc.kind, tc.field, got)
		}
	}

	// The container document must carry fields the SDK struct would have
	// dropped or renamed — proof it is the daemon's bytes.
	raw, _ := m.InspectRaw(ctx, 0, "container", cid)
	if !strings.Contains(string(raw), `"HostConfig"`) || !strings.Contains(string(raw), `"NetworkSettings"`) {
		t.Errorf("container inspect JSON is missing HostConfig/NetworkSettings: %.200s", raw)
	}
}

// DiskUsage asks the daemon for each category explicitly (the SDK no longer
// assumes all four), then sums per-object sizes itself. The existing
// "SystemAndLists" check only asserts there is no error, which an all-zero
// result — every flag forgotten — would also satisfy.
func TestIntegrationDiskUsageCountsWhatExists(t *testing.T) {
	m, ctx := newManager(t)
	ensureImage(ctx, t, m)
	startTestContainer(ctx, t, m, "dctest_diskusage")
	const vol = "dctest_diskusage_vol"
	_ = m.RemoveVolume(ctx, 0, vol, true) // leftover from a killed run (t.Cleanup never ran)
	if _, err := m.CreateVolume(ctx, 0, vol, "local", nil); err != nil {
		t.Fatalf("CreateVolume: %v", err)
	}
	t.Cleanup(func() { _ = m.RemoveVolume(ctx, 0, vol, true) })

	du, err := m.DiskUsage(ctx, 0)
	if err != nil {
		t.Fatalf("DiskUsage: %v", err)
	}
	if du.Images.Count < 1 || du.Images.Size <= 0 {
		t.Errorf("images: alpine is present, got count=%d size=%d", du.Images.Count, du.Images.Size)
	}
	if du.LayersSize <= 0 {
		t.Errorf("LayersSize = %d, want > 0 with an image present", du.LayersSize)
	}
	if du.Containers.Count < 1 {
		t.Errorf("containers: one is running, got count=%d", du.Containers.Count)
	}
	if du.Volumes.Count < 1 {
		t.Errorf("volumes: one was just created, got count=%d", du.Volumes.Count)
	}
}

package docker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/volume"
	"github.com/moby/moby/client"
)

// maxSeedSnapshotBytes bounds what one restore saves of the seed volumes on the
// Docker Commander machine, all volumes together. The containers write into
// these volumes at runtime, so their size isn't bounded by the project's files,
// and saving them without a limit could fill the disk Docker Commander itself
// runs on. A var so a test can lower it.
var maxSeedSnapshotBytes int64 = 2 << 30

// SeedSnapshot is what a project's seed volumes held before they were reseeded,
// kept on the Docker Commander machine so a restore that fails afterwards can
// put it back.
//
// Seeding writes into the volumes the running containers mount, under stable
// names, so a restore that seeded and then failed (a later seed, the file swap,
// `compose up`) left the containers reading the old revision's files while the
// API reported a failure. The project folder was rolled back; the volumes were
// not.
type SeedSnapshot struct {
	m      *Manager
	hostID int64
	dir    string
	vols   []snapVolume
}

type snapVolume struct {
	name    string
	existed bool
	tar     string // the volume's content as CopyFromContainer returned it
	// How the volume was made, so a restore that has to recreate it (the failed
	// deploy removed it) makes the same volume: an NFS or other driver volume
	// must not come back as a plain local one, nor lose its labels (the seed
	// labels are how DC finds its seed volumes).
	driver     string
	driverOpts map[string]string
	labels     map[string]string
}

// snapVolumeOf records an existing volume, as inspected, for the snapshot.
func snapVolumeOf(name, tar string, vol volume.Volume) snapVolume {
	return snapVolume{
		name: name, existed: true, tar: tar,
		driver:     vol.Driver,
		driverOpts: maps.Clone(vol.Options),
		labels:     maps.Clone(vol.Labels),
	}
}

// createOptions recreates the volume exactly as it was snapshotted.
func (v snapVolume) createOptions() client.VolumeCreateOptions {
	return client.VolumeCreateOptions{
		Name:       v.name,
		Driver:     v.driver,
		DriverOpts: maps.Clone(v.driverOpts),
		Labels:     maps.Clone(v.labels),
	}
}

// SnapshotSeedVolumes copies out the current content of every seed volume the
// binds use. A volume that doesn't exist yet is noted, so Restore removes it
// rather than leaving one the restore created.
func (m *Manager) SnapshotSeedVolumes(ctx context.Context, hostID int64, slug string, binds []ProjectBind) (*SeedSnapshot, error) {
	cli, err := m.Client(ctx, hostID)
	if err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp("", "dc-seed-snapshot-*") // 0700
	if err != nil {
		return nil, err
	}
	s := &SeedSnapshot{m: m, hostID: hostID, dir: dir}
	budget := maxSeedSnapshotBytes
	seen := map[string]bool{}
	// Reading a volume starts a helper that keeps it mounted. Close them on
	// every way out, a refused or failed snapshot included: nothing else would
	// on a remote host until the next volume browse there.
	var opened []string
	defer func() {
		for _, name := range opened {
			m.CloseVolumeBrowser(context.WithoutCancel(ctx), hostID, name)
		}
	}()
	for _, b := range binds {
		name := SeedVolumeName(slug, b.Rel)
		if seen[name] {
			continue
		}
		seen[name] = true
		info, err := cli.VolumeInspect(ctx, name, client.VolumeInspectOptions{})
		if err != nil {
			if cerrdefs.IsNotFound(err) {
				s.vols = append(s.vols, snapVolume{name: name})
				continue
			}
			s.Discard(ctx)
			return nil, fmt.Errorf("inspect seed volume %s: %w", name, err)
		}
		v := snapVolumeOf(name, filepath.Join(dir, fmt.Sprintf("%d.tar", len(s.vols))), info.Volume)
		opened = append(opened, name)
		if err := m.saveVolume(ctx, hostID, name, v.tar, &budget); err != nil {
			s.Discard(ctx)
			return nil, fmt.Errorf("snapshot seed volume %s: %w", name, err)
		}
		s.vols = append(s.vols, v)
	}
	return s, nil
}

// saveVolume writes the whole of a volume, as one TAR, to path, spending budget.
// It stops as soon as the budget is spent, so an oversized volume costs at most
// the budget on disk, and only until Discard.
func (m *Manager) saveVolume(ctx context.Context, hostID int64, volume, path string, budget *int64) error {
	rc, _, err := m.VolumeCopyFrom(ctx, hostID, volume, "/")
	if err != nil {
		return err
	}
	defer rc.Close()
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	n, err := io.Copy(f, io.LimitReader(rc, *budget+1))
	if err != nil {
		_ = f.Close()
		return err
	}
	if n > *budget {
		_ = f.Close()
		return fmt.Errorf("the seed volumes hold more than %d MiB, which is as much as a restore saves before changing them", maxSeedSnapshotBytes>>20)
	}
	*budget -= n
	return f.Close()
}

// Restore puts every snapshotted volume back as it was: its content replaced by
// the snapshot, owners and modes included, or removed if the restore created
// it. It carries on past a failing volume and reports every failure, so one
// volume that can't be restored doesn't leave the others reseeded.
func (s *SeedSnapshot) Restore(ctx context.Context) error {
	cli, err := s.m.Client(ctx, s.hostID)
	if err != nil {
		return err
	}
	// No helper may still have a volume mounted, or removing one fails "in use".
	for _, v := range s.vols {
		s.m.CloseVolumeBrowser(ctx, s.hostID, v.name)
	}
	var errs []error
	for _, v := range s.vols {
		if !v.existed {
			if _, err := cli.VolumeRemove(ctx, v.name, client.VolumeRemoveOptions{}); err != nil && !cerrdefs.IsNotFound(err) {
				errs = append(errs, fmt.Errorf("remove %s: %w", v.name, err))
			}
			continue
		}
		if err := s.m.replaceVolume(ctx, s.hostID, v); err != nil {
			errs = append(errs, fmt.Errorf("restore %s: %w", v.name, err))
		}
	}
	for _, v := range s.vols {
		s.m.CloseVolumeBrowser(ctx, s.hostID, v.name)
	}
	return errors.Join(errs...)
}

// replaceVolume empties a volume and extracts a saved TAR of it back in.
//
// The volume existed when it was snapshotted, but the failed deploy may have
// removed it (`down -v`, a recreated project). It is created explicitly first:
// the volume file browser's helper refuses a missing volume rather than let
// Docker create it implicitly (GHSA-7jmp-rrpg-9372), and that refusal is right
// for browsing, not for putting a volume back. It is recreated with the
// driver, driver options and labels the snapshot recorded.
func (m *Manager) replaceVolume(ctx context.Context, hostID int64, v snapVolume) error {
	name, tarPath := v.name, v.tar
	cli, err := m.Client(ctx, hostID)
	if err != nil {
		return err
	}
	// Only a missing volume is recreated, with the driver, options and labels
	// it had: creating over an existing one could conflict on the driver, and
	// would not change it anyway.
	if _, err := cli.VolumeInspect(ctx, name, client.VolumeInspectOptions{}); cerrdefs.IsNotFound(err) {
		if _, err := cli.VolumeCreate(ctx, v.createOptions()); err != nil {
			return fmt.Errorf("recreate the volume: %w", err)
		}
	} else if err != nil {
		return fmt.Errorf("inspect the volume: %w", err)
	}
	id, err := m.volumeHelper(ctx, hostID, name)
	if err != nil {
		return err
	}
	// Everything under the mount, dotfiles included, but not the mount itself.
	_, stderr, code, err := execCapture(ctx, cli, id, []string{"find", volfsMount, "-mindepth", "1", "-delete"})
	if err != nil {
		return err
	}
	if code != 0 {
		return fmt.Errorf("empty the volume: %s", stderr)
	}
	f, err := os.Open(tarPath)
	if err != nil {
		return err
	}
	defer f.Close()
	// The TAR's root is the mount directory itself, as CopyFromContainer
	// returned it, so it is extracted at "/". The owners in the TAR are kept
	// (the integration test checks a file a container chowned).
	return copyToContainer(ctx, cli, id, "/", f)
}

// Discard removes the snapshot's local files. Call it once the restore no
// longer needs them, whatever the outcome.
func (s *SeedSnapshot) Discard(_ context.Context) {
	if s != nil && s.dir != "" {
		_ = os.RemoveAll(s.dir)
	}
}

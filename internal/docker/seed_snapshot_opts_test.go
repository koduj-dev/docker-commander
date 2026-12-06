package docker

import (
	"reflect"
	"testing"

	"github.com/moby/moby/api/types/volume"
)

// A restore that has to recreate a removed seed volume must make the same
// volume: recreated with only a name, an NFS volume came back on local disk and
// the seed labels (how DC finds its seed volumes) were gone.
func TestSnapVolume_RecreatesWithDriverOptionsAndLabels(t *testing.T) {
	inspected := volume.Volume{
		Name:    "dc-seed-x",
		Driver:  "local",
		Options: map[string]string{"type": "nfs", "o": "addr=10.0.0.9,rw", "device": ":/export/html"},
		Labels:  map[string]string{seedVolLabel: "x", seedRelLabel: "html"},
	}
	v := snapVolumeOf("dc-seed-x", "/tmp/0.tar", inspected)
	if !v.existed || v.tar != "/tmp/0.tar" {
		t.Fatalf("snapVolumeOf lost the basics: %+v", v)
	}
	// The snapshot owns its copy: the inspect result changing later must not
	// change what is restored.
	inspected.Options["device"] = ":/elsewhere"
	inspected.Labels[seedRelLabel] = "changed"

	opts := v.createOptions()
	if opts.Name != "dc-seed-x" || opts.Driver != "local" {
		t.Errorf("recreate name/driver = %q/%q, want dc-seed-x/local", opts.Name, opts.Driver)
	}
	wantOpts := map[string]string{"type": "nfs", "o": "addr=10.0.0.9,rw", "device": ":/export/html"}
	if !reflect.DeepEqual(opts.DriverOpts, wantOpts) {
		t.Errorf("recreate driver options = %v, want %v", opts.DriverOpts, wantOpts)
	}
	wantLabels := map[string]string{seedVolLabel: "x", seedRelLabel: "html"}
	if !reflect.DeepEqual(opts.Labels, wantLabels) {
		t.Errorf("recreate labels = %v, want %v", opts.Labels, wantLabels)
	}

	// A plugin driver is kept too.
	if got := snapVolumeOf("n", "t", volume.Volume{Driver: "rexray/ebs"}).createOptions().Driver; got != "rexray/ebs" {
		t.Errorf("driver = %q, want rexray/ebs", got)
	}
}

package backup

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// crashed stands in for the process dying mid-swap: a panic skips undo().
type crashed struct{}

// A restore that dies between moving the old installation aside and moving
// the new one in leaves a marker naming where the old one went; the next
// restore (and the server, see cmd/dockercmd) refuses until someone decides.
func TestRestoreCrashMidSwapLeavesAMarker(t *testing.T) {
	src := seedDataDir(t)
	archive := filepath.Join(t.TempDir(), "b.tar.gz")
	if _, err := Create(src, archive, fakeDB{"NEW"}, ""); err != nil {
		t.Fatal(err)
	}
	dataDir := t.TempDir()
	mustWrite(t, filepath.Join(dataDir, dbFileName), "LIVE")

	var markerAtPhase2 string
	rename = func(from, to string) error {
		if strings.Contains(from, ".restore-") { // the first move of phase two
			b, _ := os.ReadFile(filepath.Join(dataDir, RestoreMarker))
			markerAtPhase2 = string(b)
			panic(crashed{})
		}
		return os.Rename(from, to)
	}
	t.Cleanup(func() { rename = os.Rename })
	func() {
		defer func() {
			if r := recover(); r != nil {
				if _, ok := r.(crashed); !ok {
					panic(r)
				}
			}
		}()
		_, _ = RestoreWithReport(archive, dataDir, "", true)
	}()
	rename = os.Rename

	aside := strings.TrimSpace(markerAtPhase2)
	if !strings.HasPrefix(filepath.Base(aside), "pre-restore-") {
		t.Fatalf("before phase two the marker should name the pre-restore folder, got %q", markerAtPhase2)
	}
	if got := read(t, filepath.Join(aside, dbFileName)); got != "LIVE" {
		t.Fatalf("the marker should point at the old installation: %q", got)
	}
	err := CheckInterruptedRestore(dataDir)
	if err == nil || !strings.Contains(err.Error(), aside) || !strings.Contains(err.Error(), "--force") {
		t.Fatalf("an interrupted restore should be reported with the folder and how to finish: %v", err)
	}
	if _, err := RestoreWithReport(archive, dataDir, "", true); err == nil || !strings.Contains(err.Error(), "interrupted") {
		t.Fatalf("a new restore over an interrupted one should refuse, even with --force: %v", err)
	}
}

// Success and a full rollback both take the marker away again.
func TestRestoreRemovesItsMarker(t *testing.T) {
	src := seedDataDir(t)
	archive := filepath.Join(t.TempDir(), "b.tar.gz")
	if _, err := Create(src, archive, fakeDB{"NEW"}, ""); err != nil {
		t.Fatal(err)
	}
	dataDir := t.TempDir()
	mustWrite(t, filepath.Join(dataDir, dbFileName), "LIVE")
	if _, err := RestoreWithReport(archive, dataDir, "", true); err != nil {
		t.Fatal(err)
	}
	if err := CheckInterruptedRestore(dataDir); err != nil {
		t.Fatalf("after a successful restore: %v", err)
	}

	rename = func(from, to string) error {
		if strings.Contains(from, ".restore-") && filepath.Base(from) == "projects" {
			return os.ErrPermission
		}
		return os.Rename(from, to)
	}
	t.Cleanup(func() { rename = os.Rename })
	if _, err := RestoreWithReport(archive, dataDir, "", true); err == nil || !strings.Contains(err.Error(), "nothing was changed") {
		t.Fatalf("want an undone restore, got %v", err)
	}
	if err := CheckInterruptedRestore(dataDir); err != nil {
		t.Fatalf("after a rolled-back restore: %v", err)
	}
}

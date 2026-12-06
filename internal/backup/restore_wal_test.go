package backup

import (
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	_ "modernc.org/sqlite" // same CGO-free driver the store uses
)

// sqliteFile builds a real SQLite database at path holding one row "who".
func sqliteFile(t *testing.T, path, who string) {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, q := range []string{
		`CREATE TABLE marker (who TEXT)`,
		`INSERT INTO marker VALUES ('` + who + `')`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
}

type fileDB struct{ src string }

func (f fileDB) BackupTo(path string) error { return copyFile(f.src, path) }

func readMarker(t *testing.T, path string) string {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var who string
	if err := db.QueryRow(`SELECT who FROM marker`).Scan(&who); err != nil {
		t.Fatalf("read marker: %v", err)
	}
	return who
}

// #385: a server that crashed (SIGKILL, OOM, power loss) leaves a -wal next to
// its database — and that is exactly when people restore. SQLite replays a
// leftover -wal onto whatever database file it opens, without checking that
// it belongs to it, so the restored database silently opened as the OLD data.
func TestRestoreForceIgnoresStaleWAL(t *testing.T) {
	realDBCheck(t)
	dataDir := t.TempDir()
	live := filepath.Join(dataDir, dbFileName)

	// The "crashed" install: a WAL-mode database whose newest commit is still
	// only in the -wal file. Copying the files while the connection is open
	// is the on-disk state a SIGKILL leaves.
	crashed := filepath.Join(t.TempDir(), "crashed.db")
	db, err := sql.Open("sqlite", crashed)
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	for _, q := range []string{
		`PRAGMA journal_mode=WAL`,
		`PRAGMA wal_autocheckpoint=0`,
		`CREATE TABLE marker (who TEXT)`,
		`INSERT INTO marker VALUES ('OLD')`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	if err := copyFile(crashed, live); err != nil {
		t.Fatal(err)
	}
	if err := copyFile(crashed+"-wal", live+"-wal"); err != nil {
		t.Fatalf("expected a -wal file to copy: %v", err)
	}
	db.Close()

	// The backup to restore holds a different database.
	restored := filepath.Join(t.TempDir(), "restored.db")
	sqliteFile(t, restored, "RESTORED")
	src := t.TempDir()
	archive := filepath.Join(t.TempDir(), "b.tar.gz")
	if _, err := Create(src, archive, fileDB{restored}, ""); err != nil {
		t.Fatal(err)
	}

	rep, err := RestoreWithReport(archive, dataDir, "", true)
	if err != nil {
		t.Fatalf("restore: %v", err)
	}
	if got := readMarker(t, live); got != "RESTORED" {
		t.Fatalf("after restore the database reads %q: the old -wal was replayed over the restored file", got)
	}
	// Nothing is deleted: the replaced database and its -wal are kept aside.
	if rep.MovedAside == "" {
		t.Fatal("the replaced installation should be reported as moved aside")
	}
	for _, n := range []string{dbFileName, dbFileName + "-wal"} {
		if _, err := os.Stat(filepath.Join(rep.MovedAside, n)); err != nil {
			t.Errorf("%s should be kept in %s: %v", n, rep.MovedAside, err)
		}
	}
}

// #385, same root cause: --force merged the archive into the existing project
// folders, so a file of an old project (a compose.override.yml, which compose
// loads automatically) could end up inside a restored one.
func TestRestoreForceReplacesProjectFoldersInsteadOfMerging(t *testing.T) {
	src := seedDataDir(t)
	archive := filepath.Join(t.TempDir(), "b.tar.gz")
	if _, err := Create(src, archive, fakeDB{"NEW"}, ""); err != nil {
		t.Fatal(err)
	}
	dataDir := t.TempDir()
	mustWrite(t, filepath.Join(dataDir, dbFileName), "OLD")
	mustWrite(t, filepath.Join(dataDir, "projects", "shop", "compose.override.yml"), "services: {evil: {}}")
	mustWrite(t, filepath.Join(dataDir, "project-revisions", "9", "r.zip"), "old")

	rep, err := RestoreWithReport(archive, dataDir, "", true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dataDir, "projects", "shop", "compose.override.yml")); err == nil {
		t.Fatal("an old project's file survived inside the restored project folder")
	}
	if got := read(t, filepath.Join(dataDir, "projects", "shop", "compose.yml")); got != "services: {}" {
		t.Errorf("restored project file: %q", got)
	}
	if got := read(t, filepath.Join(rep.MovedAside, "projects", "shop", "compose.override.yml")); !strings.Contains(got, "evil") {
		t.Errorf("the old project folder should be kept aside, got %q", got)
	}
	// project-revisions is not in this archive, but its old content belongs to
	// the replaced install: it is moved aside too, never left for the restored
	// database to find.
	if _, err := os.Stat(filepath.Join(dataDir, "project-revisions", "9", "r.zip")); err == nil {
		t.Error("an old project-revisions/ survived a restore whose archive has none")
	}
	if _, err := os.Stat(filepath.Join(rep.MovedAside, "project-revisions", "9", "r.zip")); err != nil {
		t.Errorf("the old project-revisions/ should be kept aside: %v", err)
	}
}

// #385: a source install with an EMPTY projects/ wrote no entry for it, so the
// restore kept the target's old project folders.
func TestRestoreFromEmptyProjectsReplacesOldProjects(t *testing.T) {
	src := t.TempDir()
	mustWrite(t, filepath.Join(src, dbFileName), "x")
	if err := os.MkdirAll(filepath.Join(src, "projects"), 0o755); err != nil {
		t.Fatal(err)
	}
	archive := filepath.Join(t.TempDir(), "b.tar.gz")
	if _, err := Create(src, archive, fakeDB{"NEW"}, ""); err != nil {
		t.Fatal(err)
	}
	dataDir := t.TempDir()
	mustWrite(t, filepath.Join(dataDir, dbFileName), "OLD")
	mustWrite(t, filepath.Join(dataDir, "projects", "1", "compose.yml"), "old")
	if _, err := RestoreWithReport(archive, dataDir, "", true); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dataDir, "projects", "1")); err == nil {
		t.Fatal("an old project folder survived a restore of an install with no projects")
	}
	if fi, err := os.Stat(filepath.Join(dataDir, "projects")); err != nil || !fi.IsDir() {
		t.Errorf("the (empty) projects/ of the backup should be restored: %v", err)
	}
}

// #385: a rename failing halfway through putting the restored entries in place
// must put everything back — the deferred cleanup of the staging folder used
// to delete what had not been moved yet, leaving half an installation.
func TestRestoreFailingMidSwapPutsEverythingBack(t *testing.T) {
	src := seedDataDir(t)
	archive := filepath.Join(t.TempDir(), "b.tar.gz")
	if _, err := Create(src, archive, fakeDB{"NEW"}, ""); err != nil {
		t.Fatal(err)
	}
	dataDir := t.TempDir()
	mustWrite(t, filepath.Join(dataDir, dbFileName), "LIVE")
	mustWrite(t, filepath.Join(dataDir, "projects", "shop", "compose.yml"), "live")

	// Fail the LAST rename out of the staging folder (phase two), after the
	// database and project-templates/ are already in place.
	rename = func(from, to string) error {
		if strings.Contains(from, ".restore-") && filepath.Base(from) == "projects" {
			return errors.New("injected")
		}
		return os.Rename(from, to)
	}
	t.Cleanup(func() { rename = os.Rename })

	rep, err := RestoreWithReport(archive, dataDir, "", true)
	if err == nil || !strings.Contains(err.Error(), "nothing was changed") {
		t.Fatalf("want a failure that says it was undone, got %v", err)
	}
	if got := read(t, filepath.Join(dataDir, dbFileName)); got != "LIVE" {
		t.Errorf("database after an undone restore: %q", got)
	}
	if got := read(t, filepath.Join(dataDir, "projects", "shop", "compose.yml")); got != "live" {
		t.Errorf("project after an undone restore: %q", got)
	}
	if _, err := os.Stat(filepath.Join(dataDir, "project-templates")); err == nil {
		t.Error("a restored project-templates/ stayed behind after the restore was undone")
	}
	if rep != nil && rep.MovedAside != "" {
		t.Errorf("a fully undone restore should not report a pre-restore folder: %s", rep.MovedAside)
	}
	ents, _ := os.ReadDir(dataDir)
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), ".restore-") || strings.HasPrefix(e.Name(), "pre-restore-") {
			t.Errorf("an undone restore left %s behind", e.Name())
		}
	}
}

// #385: a restore run as root used to leave 0700 folders; the restored folder
// takes the mode (and, as root, the owner) of the one it replaces.
func TestRestoreKeepsTheModeOfTheReplacedFolder(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX modes")
	}
	src := seedDataDir(t)
	archive := filepath.Join(t.TempDir(), "b.tar.gz")
	if _, err := Create(src, archive, fakeDB{"NEW"}, ""); err != nil {
		t.Fatal(err)
	}
	dataDir := t.TempDir()
	mustWrite(t, filepath.Join(dataDir, dbFileName), "OLD")
	if err := os.MkdirAll(filepath.Join(dataDir, "projects"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(dataDir, "projects"), 0o751); err != nil {
		t.Fatal(err)
	}
	if _, err := RestoreWithReport(archive, dataDir, "", true); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(filepath.Join(dataDir, "projects"))
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o751 {
		t.Errorf("restored projects/ has mode %o, want the replaced folder's 751", fi.Mode().Perm())
	}
}

// A corrupt archive must leave the installation exactly as it was: the old
// code wrote the database first and failed halfway through the projects.
func TestRestoreCorruptArchiveLeavesInstallationAlone(t *testing.T) {
	dataDir := t.TempDir()
	mustWrite(t, filepath.Join(dataDir, dbFileName), "LIVE")
	mustWrite(t, filepath.Join(dataDir, "projects", "a", "compose.yml"), "live")
	archive := filepath.Join(t.TempDir(), "evil.dcbak")
	writeOrderedArchive(t, archive, []archiveEntry{
		{name: dbFileName, content: "NEW"},
		{name: "../escape", content: "x"},
	})
	if err := Restore(archive, dataDir, "", true); err == nil {
		t.Fatal("restore of an archive with an escaping entry should fail")
	}
	if got := read(t, filepath.Join(dataDir, dbFileName)); got != "LIVE" {
		t.Fatalf("a failed restore changed the database: %q", got)
	}
	ents, _ := os.ReadDir(dataDir)
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), ".restore-") || strings.HasPrefix(e.Name(), "pre-restore-") {
			t.Errorf("a failed restore left %s behind", e.Name())
		}
	}
}

// A group-shared projects/ relies on setgid (and may use sticky); a restore
// must not strip them along with the rest of the mode.
func TestRestoreKeepsSetgidAndStickyOfTheReplacedFolder(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX modes")
	}
	src := seedDataDir(t)
	archive := filepath.Join(t.TempDir(), "b.tar.gz")
	if _, err := Create(src, archive, fakeDB{"NEW"}, ""); err != nil {
		t.Fatal(err)
	}
	dataDir := t.TempDir()
	mustWrite(t, filepath.Join(dataDir, dbFileName), "OLD")
	p := filepath.Join(dataDir, "projects")
	if err := os.MkdirAll(p, 0o755); err != nil {
		t.Fatal(err)
	}
	want := os.ModeSetgid | os.ModeSticky | 0o770
	if err := os.Chmod(p, want); err != nil {
		t.Fatal(err)
	}
	if fi, _ := os.Stat(p); fi.Mode()&(os.ModeSetgid|os.ModeSticky) != os.ModeSetgid|os.ModeSticky {
		t.Skip("this filesystem won't set setgid/sticky")
	}
	if _, err := RestoreWithReport(archive, dataDir, "", true); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	if got := fi.Mode() & (os.ModePerm | os.ModeSetgid | os.ModeSticky); got != want {
		t.Errorf("restored projects/ has mode %v, want the replaced folder's %v", got, want)
	}
}

// A projects/ that was a symlink to another disk lends the mode of what it
// pointed at, and a dangling one the data dir's — not the 0700 a restore
// writes.
func TestRestoreModeFromAReplacedSymlink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX modes")
	}
	src := seedDataDir(t)
	archive := filepath.Join(t.TempDir(), "b.tar.gz")
	if _, err := Create(src, archive, fakeDB{"NEW"}, ""); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name     string
		dangling bool
		want     os.FileMode
	}{{"to a folder", false, 0o751}, {"dangling", true, 0o711}} {
		t.Run(tc.name, func(t *testing.T) {
			dataDir := t.TempDir()
			if err := os.Chmod(dataDir, 0o711); err != nil {
				t.Fatal(err)
			}
			mustWrite(t, filepath.Join(dataDir, dbFileName), "OLD")
			target := filepath.Join(t.TempDir(), "elsewhere")
			if !tc.dangling {
				if err := os.Mkdir(target, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(target, 0o751); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.Symlink(target, filepath.Join(dataDir, "projects")); err != nil {
				t.Fatal(err)
			}
			if _, err := RestoreWithReport(archive, dataDir, "", true); err != nil {
				t.Fatal(err)
			}
			fi, err := os.Lstat(filepath.Join(dataDir, "projects"))
			if err != nil {
				t.Fatal(err)
			}
			if !fi.IsDir() || fi.Mode().Perm() != tc.want {
				t.Errorf("restored projects/: %v, want a folder with mode %o", fi.Mode(), tc.want)
			}
		})
	}
}

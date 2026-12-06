package backup

import (
	"database/sql"
	"os"
	"path/filepath"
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
	// project-revisions is not in this archive, so the existing one stays.
	if _, err := os.Stat(filepath.Join(dataDir, "project-revisions", "9", "r.zip")); err != nil {
		t.Errorf("a folder the archive doesn't bring must not be touched: %v", err)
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

package backup

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/koduj-dev/docker-commander/internal/passphrase"
)

// Most fixtures here stand in for the database with a few bytes of text. The
// tests that are about the database itself switch the real check back on with
// realDBCheck.
var productionValidateDB = validateDB

func TestMain(m *testing.M) {
	validateDB = func(string) error { return nil }
	os.Exit(m.Run())
}

func realDBCheck(t *testing.T) {
	t.Helper()
	validateDB = productionValidateDB
	t.Cleanup(func() { validateDB = func(string) error { return nil } })
}

// sqliteArchive writes a plain backup of a real SQLite database holding who.
func sqliteArchive(t *testing.T, who string) string {
	t.Helper()
	db := filepath.Join(t.TempDir(), "src.db")
	sqliteFile(t, db, who)
	src := t.TempDir()
	mustWrite(t, filepath.Join(src, "projects", "new", "compose.yml"), "new")
	archive := filepath.Join(t.TempDir(), "b.dcbak")
	if _, err := Create(src, archive, fileDB{db}, ""); err != nil {
		t.Fatal(err)
	}
	return archive
}

// liveInstall is a data dir with a real database and one project.
func liveInstall(t *testing.T) string {
	t.Helper()
	dataDir := t.TempDir()
	sqliteFile(t, filepath.Join(dataDir, dbFileName), "LIVE")
	mustWrite(t, filepath.Join(dataDir, "projects", "live", "compose.yml"), "live")
	return dataDir
}

func assertUntouched(t *testing.T, dataDir string) {
	t.Helper()
	if got := readMarker(t, filepath.Join(dataDir, dbFileName)); got != "LIVE" {
		t.Fatalf("the refused restore replaced the database: %q", got)
	}
	if got := read(t, filepath.Join(dataDir, "projects", "live", "compose.yml")); got != "live" {
		t.Fatalf("the refused restore replaced the projects: %q", got)
	}
	ents, _ := os.ReadDir(dataDir)
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), ".restore-") || strings.HasPrefix(e.Name(), "pre-restore-") || e.Name() == RestoreMarker {
			t.Errorf("the refused restore left %s behind", e.Name())
		}
	}
}

// A real round trip passes the real check (guards the check against refusing
// everything).
func TestRestoreRealDatabasePassesTheCheck(t *testing.T) {
	realDBCheck(t)
	dataDir := liveInstall(t)
	if err := Restore(sqliteArchive(t, "RESTORED"), dataDir, "", true); err != nil {
		t.Fatal(err)
	}
	if got := readMarker(t, filepath.Join(dataDir, dbFileName)); got != "RESTORED" {
		t.Fatalf("restored database reads %q", got)
	}
}

// The gzip CRC sits after the tar end marker. Reading only to the end of the
// tar never checked it, so an archive damaged there replaced the installation.
func TestRestoreRefusesABadGzipChecksum(t *testing.T) {
	realDBCheck(t)
	archive := sqliteArchive(t, "RESTORED")
	b, err := os.ReadFile(archive)
	if err != nil {
		t.Fatal(err)
	}
	// Plain archive: magic + flag byte, then the gzip stream. Its last 8 bytes
	// are CRC-32 and size; flip one CRC bit.
	if !bytes.HasPrefix(b, magic) {
		t.Fatal("unexpected archive layout")
	}
	b[len(b)-8] ^= 0x01
	if err := os.WriteFile(archive, b, 0o600); err != nil {
		t.Fatal(err)
	}
	dataDir := liveInstall(t)
	err = Restore(archive, dataDir, "", true)
	if err == nil || !strings.Contains(err.Error(), "corrupt archive") {
		t.Fatalf("a bad gzip checksum must be refused, got %v", err)
	}
	assertUntouched(t, dataDir)
}

// An archive without the database replaced the projects and left the old
// database in place, because what to move aside came from the archive.
func TestRestoreRefusesAnArchiveWithoutTheDatabase(t *testing.T) {
	archive := filepath.Join(t.TempDir(), "nodb.dcbak")
	writeOrderedArchive(t, archive, []archiveEntry{
		{name: "projects/new/compose.yml", content: "new"},
	})
	dataDir := liveInstall(t)
	err := Restore(archive, dataDir, "", true)
	if err == nil || !strings.Contains(err.Error(), "no "+dbFileName) {
		t.Fatalf("an archive without the database must be refused, got %v", err)
	}
	assertUntouched(t, dataDir)
}

// A database that is not SQLite, or is damaged, is refused before the swap.
func TestRestoreRefusesAnUnreadableDatabase(t *testing.T) {
	realDBCheck(t)
	good := filepath.Join(t.TempDir(), "good.db")
	sqliteFile(t, good, "RESTORED")
	raw, err := os.ReadFile(good)
	if err != nil {
		t.Fatal(err)
	}
	// Keep the header, wreck the b-tree pages behind it.
	broken := append([]byte{}, raw...)
	for i := 100; i < len(broken); i++ {
		broken[i] = 0xA5
	}
	// Intact pages, but the table and its index disagree: only the full
	// integrity_check sees it, and it reports rows rather than failing.
	skewed := filepath.Join(t.TempDir(), "skewed.db")
	sqliteFile(t, skewed, "RESTORED")
	indexDB(t, skewed)
	raw, err = os.ReadFile(skewed)
	if err != nil {
		t.Fatal(err)
	}
	at := bytes.Index(raw, []byte("RESTORED"))
	if at < 0 {
		t.Fatal("marker row not found in the file")
	}
	raw[at] = 'X'
	for name, content := range map[string]string{
		"not sqlite":        "just text",
		"damaged page":      string(broken),
		"index out of step": string(raw),
	} {
		t.Run(name, func(t *testing.T) {
			archive := filepath.Join(t.TempDir(), "bad.dcbak")
			writeOrderedArchive(t, archive, []archiveEntry{
				{name: dbFileName, content: content},
				{name: "projects/new/compose.yml", content: "new"},
			})
			dataDir := liveInstall(t)
			err := Restore(archive, dataDir, "", true)
			if err == nil || !strings.Contains(err.Error(), "unreadable") {
				t.Fatalf("want the database refused, got %v", err)
			}
			assertUntouched(t, dataDir)
		})
	}
}

func indexDB(t *testing.T, path string) {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE INDEX marker_who ON marker(who)`); err != nil {
		t.Fatal(err)
	}
}

// A database entry that is a folder is no database, whatever the check says.
func TestRestoreRefusesADatabaseThatIsAFolder(t *testing.T) {
	var payload bytes.Buffer
	gz := gzip.NewWriter(&payload)
	tw := tar.NewWriter(gz)
	for _, h := range []*tar.Header{
		{Name: dbFileName + "/", Mode: 0o755, Typeflag: tar.TypeDir},
		{Name: "projects/new/compose.yml", Mode: 0o644, Typeflag: tar.TypeReg, Size: 3},
	} {
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if h.Typeflag == tar.TypeReg {
			_, _ = tw.Write([]byte("new"))
		}
	}
	tw.Close()
	gz.Close()
	var out bytes.Buffer
	if err := passphrase.WritePlainTo(&out, magic, &payload); err != nil {
		t.Fatal(err)
	}
	archive := filepath.Join(t.TempDir(), "dir.dcbak")
	if err := os.WriteFile(archive, out.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	dataDir := liveInstall(t)
	err := Restore(archive, dataDir, "", true)
	if err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("want a folder named like the database refused, got %v", err)
	}
	assertUntouched(t, dataDir)
}

// The order of flushes is what makes the marker trustworthy after a power
// loss: staged files and folders before anything moves, the marker and the
// pre-restore folder before the first move, the moves aside before the first
// move in, the moves in before the marker goes, and the removal after that.
// (Whether the disk honours fsync is beyond what a test can show.)
func TestRestoreFlushesInOrder(t *testing.T) {
	src := seedDataDir(t)
	archive := filepath.Join(t.TempDir(), "b.tar.gz")
	if _, err := Create(src, archive, fakeDB{"NEW"}, ""); err != nil {
		t.Fatal(err)
	}
	dataDir := t.TempDir()
	mustWrite(t, filepath.Join(dataDir, dbFileName), "LIVE")
	mustWrite(t, filepath.Join(dataDir, "projects", "a", "compose.yml"), "live")

	markerExists := func() bool {
		_, err := os.Stat(filepath.Join(dataDir, RestoreMarker))
		return err == nil
	}
	var events []string
	var syncedFiles int
	syncFile = func(f *os.File) error { syncedFiles++; return f.Sync() }
	syncDir = func(dir string) error {
		ev := "sync:" + dir
		if dir == dataDir && markerExists() {
			ev += "+marker"
		}
		events = append(events, ev)
		return syncDirOS(dir)
	}
	rename = func(from, to string) error {
		kind := "aside"
		if strings.Contains(from, ".restore-") {
			kind = "in"
		}
		events = append(events, kind)
		return os.Rename(from, to)
	}
	t.Cleanup(func() {
		syncFile = func(f *os.File) error { return f.Sync() }
		syncDir = syncDirOS
		rename = os.Rename
	})

	rep, err := RestoreWithReport(archive, dataDir, "", true)
	if err != nil {
		t.Fatal(err)
	}
	if syncedFiles < 2 {
		t.Errorf("staged files synced: %d, want every extracted file (db + project files)", syncedFiles)
	}
	first := func(want string) int {
		for i, e := range events {
			if e == want {
				return i
			}
		}
		return -1
	}
	last := func(want string) int {
		for i := len(events) - 1; i >= 0; i-- {
			if events[i] == want {
				return i
			}
		}
		return -1
	}
	firstAside, lastAside, firstIn, lastIn := first("aside"), last("aside"), first("in"), last("in")
	if firstAside < 0 || firstIn < 0 {
		t.Fatalf("expected moves aside and in: %v", events)
	}
	stagingSync := -1
	for i, e := range events {
		if strings.HasPrefix(e, "sync:") && strings.Contains(e, ".restore-") {
			stagingSync = i
			break
		}
	}
	if stagingSync < 0 || stagingSync > firstAside {
		t.Errorf("the staged folders must be flushed before anything moves: %v", events)
	}
	if i := first("sync:" + dataDir + "+marker"); i < 0 || i > firstAside {
		t.Errorf("the marker must be flushed before the first move aside: %v", events)
	}
	between := events[lastAside+1 : firstIn]
	if !contains(between, "sync:"+rep.MovedAside) || !contains(between, "sync:"+dataDir+"+marker") {
		t.Errorf("the moves aside must be flushed before the first move in: %v", between)
	}
	after := events[lastIn+1:]
	if len(after) < 2 || after[0] != "sync:"+dataDir+"+marker" || after[len(after)-1] != "sync:"+dataDir {
		t.Errorf("after the moves in: flush with the marker still there, then flush its removal: %v", after)
	}
}

// A failed flush after the swap keeps the marker: the swap may not be on disk.
func TestRestoreKeepsTheMarkerWhenTheFinalFlushFails(t *testing.T) {
	src := seedDataDir(t)
	archive := filepath.Join(t.TempDir(), "b.tar.gz")
	if _, err := Create(src, archive, fakeDB{"NEW"}, ""); err != nil {
		t.Fatal(err)
	}
	dataDir := t.TempDir()
	mustWrite(t, filepath.Join(dataDir, dbFileName), "LIVE")
	movedIn := false
	rename = func(from, to string) error {
		if strings.Contains(from, ".restore-") {
			movedIn = true
		}
		return os.Rename(from, to)
	}
	syncDir = func(dir string) error {
		if movedIn && dir == dataDir {
			return os.ErrPermission
		}
		return syncDirOS(dir)
	}
	t.Cleanup(func() { syncDir = syncDirOS; rename = os.Rename })
	if _, err := RestoreWithReport(archive, dataDir, "", true); err == nil {
		t.Fatal("a failed final flush must be reported")
	}
	if err := CheckInterruptedRestore(dataDir); err == nil {
		t.Fatal("the marker must stay when the swap could not be flushed")
	}
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// Create never writes the database's -wal/-shm/-journal. One in an archive
// would be swapped in unchecked and replayed by SQLite on the next open.
func TestRestoreRefusesDatabaseSidecars(t *testing.T) {
	realDBCheck(t)
	good := filepath.Join(t.TempDir(), "good.db")
	sqliteFile(t, good, "RESTORED")
	raw, err := os.ReadFile(good)
	if err != nil {
		t.Fatal(err)
	}
	for _, suf := range sqliteSidecars {
		t.Run(suf, func(t *testing.T) {
			archive := filepath.Join(t.TempDir(), "side.dcbak")
			writeOrderedArchive(t, archive, []archiveEntry{
				{name: dbFileName, content: string(raw)},
				{name: dbFileName + suf, content: "replayed over the restored database"},
			})
			dataDir := liveInstall(t)
			err := Restore(archive, dataDir, "", true)
			if err == nil || !strings.Contains(err.Error(), dbFileName+suf) {
				t.Fatalf("want an archive carrying %s refused, got %v", suf, err)
			}
			assertUntouched(t, dataDir)
		})
	}
}

// A first restore into an empty data dir moves nothing aside, but it still
// installs the database before the project folders. Dying in between must
// leave the marker, so the server and another restore refuse the half
// installation.
func TestFirstRestoreIntoAnEmptyDirLeavesAMarkerWhenInterrupted(t *testing.T) {
	src := seedDataDir(t)
	archive := filepath.Join(t.TempDir(), "b.tar.gz")
	if _, err := Create(src, archive, fakeDB{"NEW"}, ""); err != nil {
		t.Fatal(err)
	}
	dataDir := t.TempDir()
	movedIn := 0
	rename = func(from, to string) error {
		if strings.Contains(from, ".restore-") {
			if movedIn++; movedIn == 2 { // one entry is in, the next never arrives
				panic(crashed{})
			}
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

	err := CheckInterruptedRestore(dataDir)
	if err == nil || !strings.Contains(err.Error(), "no previous installation") {
		t.Fatalf("an interrupted first restore must leave the marker: %v", err)
	}
	if _, err := RestoreWithReport(archive, dataDir, "", true); err == nil || !strings.Contains(err.Error(), "interrupted") {
		t.Fatalf("another restore must refuse the half installation: %v", err)
	}
}

// A first restore that completes leaves neither the marker nor an empty
// pre-restore folder behind.
func TestFirstRestoreIntoAnEmptyDirCleansUp(t *testing.T) {
	src := seedDataDir(t)
	archive := filepath.Join(t.TempDir(), "b.tar.gz")
	if _, err := Create(src, archive, fakeDB{"NEW"}, ""); err != nil {
		t.Fatal(err)
	}
	dataDir := t.TempDir()
	rep, err := RestoreWithReport(archive, dataDir, "", true)
	if err != nil {
		t.Fatal(err)
	}
	if rep.MovedAside != "" {
		t.Errorf("nothing was replaced, yet MovedAside = %q", rep.MovedAside)
	}
	ents, _ := os.ReadDir(dataDir)
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), "pre-restore-") || e.Name() == RestoreMarker {
			t.Errorf("a completed first restore left %s behind", e.Name())
		}
	}
}

// A rollback flushes the moves back before the marker goes; otherwise a crash
// right after could bring back a half-swapped dir with no marker to say so.
func TestRestoreRollbackFlushesBeforeDroppingTheMarker(t *testing.T) {
	src := seedDataDir(t)
	archive := filepath.Join(t.TempDir(), "b.tar.gz")
	if _, err := Create(src, archive, fakeDB{"NEW"}, ""); err != nil {
		t.Fatal(err)
	}
	dataDir := t.TempDir()
	mustWrite(t, filepath.Join(dataDir, dbFileName), "LIVE")
	mustWrite(t, filepath.Join(dataDir, "projects", "a", "compose.yml"), "live")

	markerExists := func() bool {
		_, err := os.Stat(filepath.Join(dataDir, RestoreMarker))
		return err == nil
	}
	var events []string
	failed := false
	syncDir = func(dir string) error {
		ev := "sync:" + dir
		if dir == dataDir && markerExists() {
			ev += "+marker"
		}
		events = append(events, ev)
		return syncDirOS(dir)
	}
	rename = func(from, to string) error {
		if strings.Contains(from, ".restore-") && filepath.Base(from) == "projects" && !failed {
			failed = true
			return os.ErrPermission
		}
		events = append(events, "rename")
		return os.Rename(from, to)
	}
	t.Cleanup(func() { syncDir = syncDirOS; rename = os.Rename })

	rep, err := RestoreWithReport(archive, dataDir, "", true)
	if err == nil || !strings.Contains(err.Error(), "nothing was changed") {
		t.Fatalf("want a full rollback, got %v", err)
	}
	if got := read(t, filepath.Join(dataDir, dbFileName)); got != "LIVE" {
		t.Fatalf("rollback did not put the database back: %q", got)
	}
	lastRename := -1
	for i, e := range events {
		if e == "rename" {
			lastRename = i
		}
	}
	after := events[lastRename+1:]
	if !contains(after, "sync:"+dataDir+"+marker") {
		t.Errorf("the moves back must be flushed while the marker is still there: %v", after)
	}
	if len(after) == 0 || after[len(after)-1] != "sync:"+dataDir {
		t.Errorf("the marker's removal must be flushed last: %v", after)
	}
	if markerExists() || rep.MovedAside != "" {
		t.Errorf("a full rollback leaves no marker and no pre-restore folder (aside %q)", rep.MovedAside)
	}
}

package backup

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/koduj-dev/docker-commander/internal/passphrase"
)

// fakeDB stands in for the store's VACUUM INTO snapshot.
type fakeDB struct{ content string }

func (f fakeDB) BackupTo(path string) error {
	return os.WriteFile(path, []byte(f.content), 0o600)
}

// seedDataDir builds a data dir that looks like a real installation.
func seedDataDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	mustWrite(t, filepath.Join(dir, dbFileName), "ORIGINAL-DB")
	mustWrite(t, filepath.Join(dir, "projects", "shop", "compose.yml"), "services: {}")
	mustWrite(t, filepath.Join(dir, "projects", "shop", "html", "index.html"), "<h1>hi</h1>")
	mustWrite(t, filepath.Join(dir, "project-templates", "7", "compose.yml"), "name: t")
	return dir
}

func mustWrite(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func read(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(b)
}

func TestBackupRestoreRoundTrip(t *testing.T) {
	src := seedDataDir(t)
	archive := filepath.Join(t.TempDir(), "b.tar.gz")

	if _, err := Create(src, archive, fakeDB{"SNAPSHOT-DB"}, ""); err != nil {
		t.Fatalf("create: %v", err)
	}
	dst := filepath.Join(t.TempDir(), "restored")
	if err := Restore(archive, dst, "", false); err != nil {
		t.Fatalf("restore: %v", err)
	}

	// The database comes from the SNAPSHOT, not from a raw copy of the live file —
	// that's the whole point of going through VACUUM INTO.
	if got := read(t, filepath.Join(dst, dbFileName)); got != "SNAPSHOT-DB" {
		t.Errorf("database = %q, want the consistent snapshot", got)
	}
	if got := read(t, filepath.Join(dst, "projects", "shop", "compose.yml")); got != "services: {}" {
		t.Errorf("project file not restored: %q", got)
	}
	if got := read(t, filepath.Join(dst, "projects", "shop", "html", "index.html")); got != "<h1>hi</h1>" {
		t.Errorf("nested project file not restored: %q", got)
	}
	if got := read(t, filepath.Join(dst, "project-templates", "7", "compose.yml")); got != "name: t" {
		t.Errorf("template not restored: %q", got)
	}
}

// TestBackupRestoreRoundTrip_ProjectRevisions is the regression test for the
// finding that dataDirEntries omitted project-revisions: a "complete" backup
// carried a revision's DB row (which reads valid=true) but not the on-disk
// zip snapshot it points at, so a restored instance's revision diff/restore
// would fail at os.ReadFile despite the DB claiming the revision was fine.
func TestBackupRestoreRoundTrip_ProjectRevisions(t *testing.T) {
	src := seedDataDir(t)
	mustWrite(t, filepath.Join(src, "project-revisions", "3", "1.zip"), "PK-ZIP-CONTENT")
	archive := filepath.Join(t.TempDir(), "b.tar.gz")

	if _, err := Create(src, archive, fakeDB{"SNAPSHOT-DB"}, ""); err != nil {
		t.Fatalf("create: %v", err)
	}
	dst := filepath.Join(t.TempDir(), "restored")
	if err := Restore(archive, dst, "", false); err != nil {
		t.Fatalf("restore: %v", err)
	}

	if got := read(t, filepath.Join(dst, "project-revisions", "3", "1.zip")); got != "PK-ZIP-CONTENT" {
		t.Errorf("revision snapshot not restored: %q", got)
	}
}

func TestBackupRestoreRoundTrip_Encrypted(t *testing.T) {
	src := seedDataDir(t)
	archive := filepath.Join(t.TempDir(), "b.enc")

	if _, err := Create(src, archive, fakeDB{"SNAPSHOT-DB"}, "correct horse battery"); err != nil {
		t.Fatalf("create: %v", err)
	}
	// The payload must not be readable without the passphrase.
	raw, err := os.ReadFile(archive)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, []byte("SNAPSHOT-DB")) || bytes.Contains(raw, []byte("services: {}")) {
		t.Error("SECURITY: an encrypted archive still contains plaintext content")
	}

	dst := filepath.Join(t.TempDir(), "restored")
	if err := Restore(archive, dst, "correct horse battery", false); err != nil {
		t.Fatalf("restore: %v", err)
	}
	if got := read(t, filepath.Join(dst, dbFileName)); got != "SNAPSHOT-DB" {
		t.Errorf("database = %q", got)
	}
}

// PENTEST: a wrong passphrase must fail closed, and must not be distinguishable
// from a tampered archive (GCM treats both as an auth failure).
func TestPentestWrongPassphraseFails(t *testing.T) {
	src := seedDataDir(t)
	archive := filepath.Join(t.TempDir(), "b.enc")
	if _, err := Create(src, archive, fakeDB{"DB"}, "right"); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(t.TempDir(), "restored")
	err := Restore(archive, dst, "wrong", false)
	if err == nil {
		t.Fatal("SECURITY: restore succeeded with the wrong passphrase")
	}
	if !strings.Contains(err.Error(), "wrong passphrase") {
		t.Errorf("unhelpful error: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dst, dbFileName)); err == nil {
		t.Error("SECURITY: a database was written despite the failure")
	}
}

// PENTEST: an encrypted archive restored without a passphrase must say so rather
// than producing garbage or a partial restore.
func TestPentestEncryptedArchiveNeedsPassphrase(t *testing.T) {
	src := seedDataDir(t)
	archive := filepath.Join(t.TempDir(), "b.enc")
	if _, err := Create(src, archive, fakeDB{"DB"}, "pw"); err != nil {
		t.Fatal(err)
	}
	if err := Restore(archive, filepath.Join(t.TempDir(), "r"), "", false); !errors.Is(err, ErrPassphraseRequired) {
		t.Errorf("want ErrPassphraseRequired, got %v", err)
	}
}

// PENTEST: tampering with one byte of the ciphertext must be detected.
func TestPentestTamperedArchiveRejected(t *testing.T) {
	src := seedDataDir(t)
	archive := filepath.Join(t.TempDir(), "b.enc")
	if _, err := Create(src, archive, fakeDB{"DB"}, "pw"); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(archive)
	if err != nil {
		t.Fatal(err)
	}
	raw[len(raw)-1] ^= 0xff // flip a bit in the sealed payload
	if err := os.WriteFile(archive, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Restore(archive, filepath.Join(t.TempDir(), "r"), "pw", false); err == nil {
		t.Error("SECURITY: a tampered archive restored without complaint")
	}
}

func TestRestoreRefusesUnrelatedFile(t *testing.T) {
	f := filepath.Join(t.TempDir(), "notabackup.tar.gz")
	mustWrite(t, f, "just some bytes")
	if err := Restore(f, filepath.Join(t.TempDir(), "r"), "", false); !errors.Is(err, ErrNotABackup) {
		t.Errorf("want ErrNotABackup, got %v", err)
	}
}

// Restoring over a live installation must be refused unless forced — a mistyped
// path should not be able to destroy a running instance.
func TestRestoreRefusesExistingInstallation(t *testing.T) {
	src := seedDataDir(t)
	archive := filepath.Join(t.TempDir(), "b.tar.gz")
	if _, err := Create(src, archive, fakeDB{"NEW"}, ""); err != nil {
		t.Fatal(err)
	}
	existing := t.TempDir()
	mustWrite(t, filepath.Join(existing, dbFileName), "LIVE-DB")

	err := Restore(archive, existing, "", false)
	if err == nil {
		t.Fatal("restore over an existing installation should be refused")
	}
	if !strings.Contains(err.Error(), "--force") {
		t.Errorf("the error should point at --force: %v", err)
	}
	if got := read(t, filepath.Join(existing, dbFileName)); got != "LIVE-DB" {
		t.Errorf("the live database was modified: %q", got)
	}

	// With --force it goes through.
	if err := Restore(archive, existing, "", true); err != nil {
		t.Fatalf("forced restore: %v", err)
	}
	if got := read(t, filepath.Join(existing, dbFileName)); got != "NEW" {
		t.Errorf("forced restore did not replace the database: %q", got)
	}
}

// writeEvilArchive hand-builds an archive whose entries try to escape the data dir.
func writeEvilArchive(t *testing.T, path string, entries map[string]string, symlinks map[string]string) {
	t.Helper()
	var payload bytes.Buffer
	gz := gzip.NewWriter(&payload)
	tw := tar.NewWriter(gz)
	for name, content := range entries {
		if err := tw.WriteHeader(&tar.Header{
			Name: name, Mode: 0o644, Size: int64(len(content)), Typeflag: tar.TypeReg,
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	for name, target := range symlinks {
		if err := tw.WriteHeader(&tar.Header{
			Name: name, Mode: 0o777, Typeflag: tar.TypeSymlink, Linkname: target,
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	if err := passphrase.WritePlainTo(&out, magic, &payload); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, out.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
}

// PENTEST: "tar slip" — an entry whose path climbs out of the data dir must be
// refused. A backup is usually your own file, but it may have been mailed around,
// and restore runs as the service account.
func TestPentestTarSlipRefused(t *testing.T) {
	base := t.TempDir()
	dataDir := filepath.Join(base, "data")
	outside := filepath.Join(base, "pwned.txt")

	for _, name := range []string{
		"../pwned.txt",
		"../../pwned.txt",
		"projects/../../pwned.txt",
		"/etc/pwned.txt",
	} {
		archive := filepath.Join(t.TempDir(), "evil.tar.gz")
		writeEvilArchive(t, archive, map[string]string{name: "OWNED"}, nil)

		err := Restore(archive, dataDir, "", true)
		if err == nil && name != "/etc/pwned.txt" {
			t.Errorf("SECURITY: entry %q was accepted", name)
		}
		if _, statErr := os.Stat(outside); statErr == nil {
			t.Fatalf("SECURITY: entry %q wrote outside the data dir", name)
		}
	}
}

// PENTEST: a symlink whose target escapes the data dir must be refused too —
// otherwise a later write through that link lands anywhere on the filesystem.
func TestPentestEscapingSymlinkRefused(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation needs privileges on Windows")
	}
	base := t.TempDir()
	dataDir := filepath.Join(base, "data")
	archive := filepath.Join(t.TempDir(), "evil.tar.gz")
	writeEvilArchive(t, archive, nil, map[string]string{
		"projects/escape": "../../../../etc",
	})

	if err := Restore(archive, dataDir, "", true); err == nil {
		t.Error("SECURITY: a symlink escaping the data dir was accepted")
	}
	if fi, err := os.Lstat(filepath.Join(dataDir, "projects", "escape")); err == nil {
		t.Errorf("SECURITY: the escaping symlink was created (%v)", fi.Mode())
	}
}

// The archive must be 0600: it carries the encryption key next to every
// ciphertext, so a world-readable backup is a secret leak.
func TestBackupFileIsPrivate(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX modes")
	}
	src := seedDataDir(t)
	for _, pass := range []string{"", "pw"} {
		archive := filepath.Join(t.TempDir(), "b")
		if _, err := Create(src, archive, fakeDB{"DB"}, pass); err != nil {
			t.Fatal(err)
		}
		fi, err := os.Stat(archive)
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm() != 0o600 {
			t.Errorf("archive mode = %v, want 0600 (passphrase=%q)", fi.Mode().Perm(), pass)
		}
	}
}

// A data dir with no projects yet must still back up and restore cleanly.
func TestBackupWithNoProjects(t *testing.T) {
	dir := t.TempDir()
	mustWrite(t, filepath.Join(dir, dbFileName), "DB")
	archive := filepath.Join(t.TempDir(), "b.tar.gz")
	if _, err := Create(dir, archive, fakeDB{"DB"}, ""); err != nil {
		t.Fatalf("create: %v", err)
	}
	dst := filepath.Join(t.TempDir(), "r")
	if err := Restore(archive, dst, "", false); err != nil {
		t.Fatalf("restore: %v", err)
	}
	if got := read(t, filepath.Join(dst, dbFileName)); got != "DB" {
		t.Errorf("db = %q", got)
	}
}

// Ownership must not travel: uids mean something different on the restore host.
func TestArchiveDropsOwnership(t *testing.T) {
	src := seedDataDir(t)
	archive := filepath.Join(t.TempDir(), "b.tar.gz")
	if _, err := Create(src, archive, fakeDB{"DB"}, ""); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(archive)
	if err != nil {
		t.Fatal(err)
	}
	gz, err := gzip.NewReader(bytes.NewReader(raw[len(magic)+1:]))
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if err != nil {
			break
		}
		if hdr.Uid != 0 || hdr.Gid != 0 || hdr.Uname != "" || hdr.Gname != "" {
			t.Errorf("entry %q leaks ownership: uid=%d gid=%d", hdr.Name, hdr.Uid, hdr.Gid)
		}
	}
}

// archiveEntry is one tar record, written in the order given — order matters for
// the attack below, where a symlink has to exist before the write that follows it.
type archiveEntry struct {
	name     string
	linkname string // non-empty ⇒ symlink
	content  string
}

// writeOrderedArchive builds a .dcbak whose entries keep their given order.
func writeOrderedArchive(t *testing.T, path string, entries []archiveEntry) {
	t.Helper()
	var payload bytes.Buffer
	gz := gzip.NewWriter(&payload)
	tw := tar.NewWriter(gz)
	for _, e := range entries {
		hdr := &tar.Header{Name: e.name, Mode: 0o755, Typeflag: tar.TypeReg, Size: int64(len(e.content))}
		if e.linkname != "" {
			hdr = &tar.Header{Name: e.name, Mode: 0o777, Typeflag: tar.TypeSymlink, Linkname: e.linkname}
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if e.linkname == "" {
			if _, err := tw.Write([]byte(e.content)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := passphrase.WritePlainTo(&out, magic, &payload); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, out.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
}

// PENTEST: an ABSOLUTE symlink target escapes the jail that a relative one hits.
//
// filepath.Join(dir, "/etc/cron.d") is dir/etc/cron.d — Join treats the absolute
// path as a relative component and cleans it — so validating the *joined* form
// says "inside the data dir" while os.Symlink then stores the original absolute
// target. A following regular-file entry is opened with O_CREATE|O_TRUNC, which
// follows the link, and the write lands wherever it points.
//
// TestPentestEscapingSymlinkRefused covers only the relative "../../../../etc"
// form, which is why this survived: same class, different spelling.
func TestPentestAbsoluteSymlinkTargetRefused(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation needs privileges on Windows")
	}
	victimDir := t.TempDir() // stands in for /etc/cron.d
	victim := filepath.Join(victimDir, "pwn")
	base := t.TempDir()
	dataDir := filepath.Join(base, "data")
	archive := filepath.Join(t.TempDir(), "evil.dcbak")

	writeOrderedArchive(t, archive, []archiveEntry{
		{name: "projects/evil", linkname: victimDir},
		{name: "projects/evil/pwn", content: "PWNED"},
	})

	err := Restore(archive, dataDir, "", true)

	// The write must not have happened, whatever the error handling looks like.
	if _, statErr := os.Stat(victim); statErr == nil {
		got, _ := os.ReadFile(victim)
		t.Fatalf("SECURITY: restore wrote through an absolute symlink to %s (content %q, err %v)", victim, got, err)
	}
	if err == nil {
		t.Error("SECURITY: an archive with an absolute symlink target was accepted")
	}
	if fi, lerr := os.Lstat(filepath.Join(dataDir, "projects", "evil")); lerr == nil {
		t.Errorf("SECURITY: the escaping symlink was created (%v)", fi.Mode())
	}
}

// PENTEST: even a symlink whose target stays inside the data dir must not become
// a write path for a later entry — the jail is about where bytes land, and a
// legitimate-looking link plus a traversing name is the same escape in two steps.
func TestPentestWriteThroughSymlinkIsRefused(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation needs privileges on Windows")
	}
	victimDir := t.TempDir()
	base := t.TempDir()
	dataDir := filepath.Join(base, "data")
	archive := filepath.Join(t.TempDir(), "evil.dcbak")

	// A relative target that resolves out of the data dir once it is followed.
	rel, err := filepath.Rel(filepath.Join(dataDir, "projects"), victimDir)
	if err != nil {
		t.Fatal(err)
	}
	writeOrderedArchive(t, archive, []archiveEntry{
		{name: "projects/link", linkname: rel},
		{name: "projects/link/pwn", content: "PWNED"},
	})

	_ = Restore(archive, dataDir, "", true)
	if _, statErr := os.Stat(filepath.Join(victimDir, "pwn")); statErr == nil {
		t.Fatal("SECURITY: restore wrote through a relative symlink out of the data dir")
	}
}

// A symlink inside the data dir is not backed up, and the caller is told.
//
// Walk never descends into a link, so its contents were never in the archive —
// the old code stored the link itself, which made the backup look complete while
// quietly omitting whatever it pointed at. Someone who moved projects/ to a
// bigger disk had a backup without their projects and no way to know.
func TestBackupSkipsSymlinksAndReportsThem(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation needs privileges on Windows")
	}
	src := seedDataDir(t)
	elsewhere := t.TempDir()
	if err := os.WriteFile(filepath.Join(elsewhere, "big.bin"), []byte("not in the backup"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(elsewhere, filepath.Join(src, "projects", "moved")); err != nil {
		t.Fatal(err)
	}

	archive := filepath.Join(t.TempDir(), "b.dcbak")
	rep, err := Create(src, archive, fakeDB{"DB"}, "")
	if err != nil {
		t.Fatal(err)
	}

	if len(rep.SkippedLinks) != 1 || rep.SkippedLinks[0] != "projects/moved" {
		t.Errorf("the link should be named in the report, got %v", rep.SkippedLinks)
	}
	if rep.Bytes <= 0 {
		t.Error("the report should carry the size of what was included")
	}

	// And the archive genuinely has no entry for it — neither the link nor the
	// data behind it.
	for _, name := range entryNames(t, archive) {
		if strings.Contains(name, "moved") || strings.Contains(name, "big.bin") {
			t.Errorf("the archive should not contain %q", name)
		}
	}
}

// PENTEST: backups no longer carry symlinks, so an archive containing one was
// either crafted or predates that rule. Restoring it would recreate a write path
// out of the data dir — the class of bug that absolute targets already exploited
// once — so it is refused outright rather than jailed and hoped about.
func TestPentestRestoreRefusesAnySymlinkEntry(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation needs privileges on Windows")
	}
	base := t.TempDir()
	dataDir := filepath.Join(base, "data")
	archive := filepath.Join(t.TempDir(), "evil.dcbak")
	// A perfectly well-behaved relative link, entirely inside the data dir: even
	// this is refused, because the rule is "no links", not "no escaping links".
	writeOrderedArchive(t, archive, []archiveEntry{
		{name: "projects/inside", linkname: "sibling"},
	})

	if err := Restore(archive, dataDir, "", true); err == nil {
		t.Error("SECURITY: a symlink entry was restored")
	}
	if _, err := os.Lstat(filepath.Join(dataDir, "projects", "inside")); err == nil {
		t.Error("SECURITY: the symlink was created")
	}
}

// entryNames lists the tar entries inside a plain (unencrypted) archive.
func entryNames(t *testing.T, archive string) []string {
	t.Helper()
	f, err := os.Open(archive)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	hdr := make([]byte, len(magic)+1)
	if _, err := io.ReadFull(f, hdr); err != nil {
		t.Fatal(err)
	}
	gz, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	defer gz.Close()
	var names []string
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		names = append(names, h.Name)
	}
	return names
}

// The reported size must include the database, which is usually the largest
// single thing in the archive. Counting only the file tree made the CLI's size
// line quietly mean "everything except the part you care about most".
func TestBackupReportCountsTheDatabase(t *testing.T) {
	src := seedDataDir(t)
	// A database big enough that omitting it cannot hide inside rounding.
	db := fakeDB{strings.Repeat("D", 4096)}

	rep, err := Create(src, filepath.Join(t.TempDir(), "b.dcbak"), db, "")
	if err != nil {
		t.Fatal(err)
	}

	var files int64
	for _, rel := range []string{
		filepath.Join("projects", "shop", "compose.yml"),
		filepath.Join("projects", "shop", "html", "index.html"),
		filepath.Join("project-templates", "7", "compose.yml"),
	} {
		fi, err := os.Stat(filepath.Join(src, rel))
		if err != nil {
			t.Fatal(err)
		}
		files += fi.Size()
	}

	if want := files + 4096; rep.Bytes != want {
		t.Errorf("report says %d bytes, want %d (%d of files + a %d-byte database)",
			rep.Bytes, want, files, 4096)
	}
}

// PENTEST: a --force restore over an existing install must not write through
// a symlink that is already in the data dir. The archive itself is clean —
// "projects/link/pwn" is an ordinary name — but if projects/link points out
// of the data dir, following it lands the bytes anywhere.
func TestPentestRestoreDoesNotFollowExistingSymlinkOut(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation needs privileges on Windows")
	}
	victimDir := t.TempDir()
	dataDir := filepath.Join(t.TempDir(), "data")
	if err := os.MkdirAll(filepath.Join(dataDir, "projects"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victimDir, filepath.Join(dataDir, "projects", "link")); err != nil {
		t.Fatal(err)
	}
	archive := filepath.Join(t.TempDir(), "plain.dcbak")
	writeOrderedArchive(t, archive, []archiveEntry{
		{name: "projects/link/pwn", content: "PWNED"},
	})

	// Restore unpacks into a fresh staging folder and moves the old projects/
	// aside instead of writing into it, so the link is never written through.
	// Whether the restore then succeeds does not matter; what lands where does.
	rep, _ := RestoreWithReport(archive, dataDir, "", true)
	if _, err := os.Stat(filepath.Join(victimDir, "pwn")); err == nil {
		t.Fatal("SECURITY: restore wrote outside the data dir through an existing symlink")
	}
	if rep != nil && rep.MovedAside != "" {
		if fi, err := os.Lstat(filepath.Join(rep.MovedAside, "projects", "link")); err != nil || fi.Mode()&os.ModeSymlink == 0 {
			t.Errorf("the old link should be kept aside untouched: %v", err)
		}
	}
}

// projects/ itself moved to a bigger disk and linked back is the case the
// manual names: it is not in the archive, and the report must say so.
func TestBackupReportsSymlinkedTopLevelFolder(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation needs privileges on Windows")
	}
	src := t.TempDir()
	mustWrite(t, filepath.Join(src, dbFileName), "DB")
	elsewhere := t.TempDir()
	mustWrite(t, filepath.Join(elsewhere, "shop", "compose.yml"), "services: {}")
	if err := os.Symlink(elsewhere, filepath.Join(src, "projects")); err != nil {
		t.Fatal(err)
	}

	archive := filepath.Join(t.TempDir(), "b.dcbak")
	rep, err := Create(src, archive, fakeDB{"DB"}, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.SkippedLinks) != 1 || rep.SkippedLinks[0] != "projects" {
		t.Errorf("a symlinked projects/ should be named in the report, got %v", rep.SkippedLinks)
	}
	for _, name := range entryNames(t, archive) {
		if strings.HasPrefix(name, "projects") {
			t.Errorf("the archive should not contain %q", name)
		}
	}
}

// PENTEST: a folder swapped for a link out of the data dir after the walk
// listed it (a container with the project mounted can do that mid-backup)
// must not pull outside files into the archive.
func TestPentestBackupIgnoresFolderSwappedMidWalk(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation needs privileges on Windows")
	}
	src := seedDataDir(t)
	victim := t.TempDir()
	mustWrite(t, filepath.Join(victim, "index.html"), "HOST-SECRET")

	fired := false
	testHookWalkEntry = func(root, rel string) {
		if rel != "shop/html" || fired { // seen as a folder, swapped before it is read
			return
		}
		fired = true
		html := filepath.Join(root, "shop", "html")
		if err := os.RemoveAll(html); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(victim, html); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { testHookWalkEntry = nil })

	archive := filepath.Join(t.TempDir(), "b.dcbak")
	_, err := Create(src, archive, fakeDB{"DB"}, "")
	if !fired {
		t.Fatal("the walk never reached shop/html through addTree")
	}
	if err != nil {
		return // refusing the backup is a fine outcome
	}
	// The real shop/html was removed by the swap, so any entry under it can
	// only have come through the link.
	for _, name := range entryNames(t, archive) {
		if strings.Contains(name, "shop/html/") {
			t.Fatalf("SECURITY: the backup archived %q through a swapped-in link", name)
		}
	}
}

// A projects/ link whose disk is unplugged is still a link the backup leaves
// out, and the report must name it rather than take it for "not created yet".
func TestBackupReportsDanglingTopLevelLink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation needs privileges on Windows")
	}
	src := t.TempDir()
	mustWrite(t, filepath.Join(src, dbFileName), "DB")
	if err := os.Symlink(filepath.Join(t.TempDir(), "unplugged"), filepath.Join(src, "projects")); err != nil {
		t.Fatal(err)
	}
	rep, err := Create(src, filepath.Join(t.TempDir(), "b.dcbak"), fakeDB{"DB"}, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.SkippedLinks) != 1 || rep.SkippedLinks[0] != "projects" {
		t.Errorf("a dangling projects/ link should be named in the report, got %v", rep.SkippedLinks)
	}
}

// PENTEST: projects/ itself swapped for a link out of the data dir after it
// was checked must not be archived from its new target.
func TestPentestBackupIgnoresTopLevelFolderSwapped(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation needs privileges on Windows")
	}
	src := seedDataDir(t)
	victim := t.TempDir()
	mustWrite(t, filepath.Join(victim, "stolen", "compose.yml"), "HOST-SECRET")

	fired := false
	testHookWalkEntry = func(root, rel string) {
		if root != src || rel != "projects" || fired {
			return
		}
		fired = true
		if err := os.RemoveAll(filepath.Join(src, "projects")); err != nil {
			t.Error(err)
		}
		if err := os.Symlink(victim, filepath.Join(src, "projects")); err != nil {
			t.Error(err)
		}
	}
	t.Cleanup(func() { testHookWalkEntry = nil })

	archive := filepath.Join(t.TempDir(), "b.dcbak")
	_, err := Create(src, archive, fakeDB{"DB"}, "")
	if !fired {
		t.Fatal("the backup never reached projects/ through addTree")
	}
	if err != nil {
		return // refusing the backup is a fine outcome
	}
	for _, name := range entryNames(t, archive) {
		if strings.Contains(name, "stolen") {
			t.Fatalf("SECURITY: the backup archived %q from outside the data dir", name)
		}
	}
}

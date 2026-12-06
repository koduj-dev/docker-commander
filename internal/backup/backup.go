// Package backup creates and restores a complete snapshot of a Docker Commander
// installation: the SQLite database plus the on-disk project and template files.
//
// Everything the app needs lives under the data dir, and — importantly — that
// includes BOTH secrets keys (the JWT signing secret and the at-rest encryption
// key are rows in the database itself). That makes a backup self-contained: it can
// be restored onto a fresh machine and simply works.
//
// It also means the archive is, in practice, equivalent to the plaintext of every
// stored secret — host TLS keys, the SMTP and LDAP passwords, registry
// credentials — because the key sits next to the ciphertext. So the archive is
// written 0600, and a passphrase can be supplied to encrypt it (AES-256-GCM with
// an Argon2id-derived key). Without one, Create still works but the caller is
// expected to warn.
package backup

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	_ "modernc.org/sqlite" // checks the restored database before it replaces the live one

	"github.com/koduj-dev/docker-commander/internal/passphrase"
)

// magic identifies a Docker Commander backup and its format version, so a restore
// fails loudly on an unrelated or future file rather than misreading it.
var magic = []byte("DCBAK1\n")

// ErrPassphraseRequired is returned when restoring an encrypted archive without
// one (or with the wrong one — the two are indistinguishable by design). It is
// an alias for internal/passphrase's sentinel so existing callers checking
// backup.ErrPassphraseRequired keep working unchanged.
var ErrPassphraseRequired = passphrase.ErrPassphraseRequired

// ErrNotABackup is returned when the file isn't a Docker Commander backup.
var ErrNotABackup = errors.New("backup: not a Docker Commander backup archive")

// dataDirEntries are the directories copied verbatim alongside the database.
// Anything else under the data dir (e.g. a tls/ folder written by --make-certs)
// is deliberately left out: it is reproducible and may be machine-specific.
//
// project-revisions holds the per-revision file snapshots (zips) that
// project_revisions DB rows point at — without it, a restored database can
// report a revision as valid while its snapshot is gone, and diff/restore of
// that revision fails.
var dataDirEntries = []string{"projects", "project-templates", "project-revisions"}

// dbFileName is the database's name inside the archive and in the data dir.
const dbFileName = "docker-commander.db"

// SQLiteBackuper snapshots the live database. The store implements it with
// `VACUUM INTO`, which is the only safe way to copy a WAL-mode database that is
// in use: a plain file copy can miss committed data still in the -wal file, or
// catch a write in progress.
type SQLiteBackuper interface {
	BackupTo(path string) error
}

// Report describes what a backup did and, more importantly, what it left out.
type Report struct {
	// Bytes is the uncompressed size of everything that went in, so an
	// unexpectedly large data dir is visible rather than discovered later.
	Bytes int64
	// SkippedLinks are paths inside the data dir that are symbolic links. Their
	// CONTENTS are not in the backup, and never were — filepath.Walk does not
	// follow links, so the old code stored the link and silently left the data
	// behind. Now they are skipped outright and named here, because a backup that
	// quietly omits a directory is worse than one that refuses to.
	SkippedLinks []string
	// ChangedFiles are files that grew or shrank while they were being read —
	// typically a log or data file a running container writes into its project
	// folder. Each is stored as it was when the backup began reading it (a
	// grown file cut at that size, a shrunk one padded with zero bytes), so the
	// backup completes, and they are named here because that copy may not be
	// consistent.
	ChangedFiles []string
}

// Create writes a backup of dataDir to out. When passphrase is non-empty the
// payload is encrypted. db may be nil, in which case the database file is copied
// as-is — only safe when the app is not running.
func Create(dataDir, out string, db SQLiteBackuper, pass string) (*Report, error) {
	tmpDir, err := os.MkdirTemp("", "dc-backup-*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmpDir)
	rep := &Report{}

	// 1. Consistent database snapshot.
	dbSnapshot := filepath.Join(tmpDir, dbFileName)
	if db != nil {
		if err := db.BackupTo(dbSnapshot); err != nil {
			return nil, fmt.Errorf("snapshot database: %w", err)
		}
	} else {
		if err := copyFile(filepath.Join(dataDir, dbFileName), dbSnapshot); err != nil {
			return nil, fmt.Errorf("copy database: %w", err)
		}
	}

	// 2. Build the tar.gz payload in memory-free streaming fashion to a temp file.
	payload := filepath.Join(tmpDir, "payload.tgz")
	if err := writeArchive(payload, dataDir, dbSnapshot, rep); err != nil {
		return nil, err
	}

	// 3. Emit, encrypting if asked. 0600 either way: even encrypted, this file is
	// the whole installation.
	f, err := os.OpenFile(out, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if pass == "" {
		pf, err := os.Open(payload)
		if err != nil {
			return nil, err
		}
		defer pf.Close()
		if err := passphrase.WritePlainTo(f, magic, pf); err != nil {
			return nil, err
		}
		return rep, nil
	}
	plain, err := os.ReadFile(payload)
	if err != nil {
		return nil, err
	}
	if err := passphrase.SealTo(f, magic, plain, pass); err != nil {
		return nil, err
	}
	return rep, nil
}

// writeArchive tars the database snapshot and the data directories.
func writeArchive(out, dataDir, dbSnapshot string, rep *Report) error {
	f, err := os.Create(out)
	if err != nil {
		return err
	}
	defer f.Close()
	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)

	if err := addFile(tw, dbSnapshot, dbFileName); err != nil {
		return err
	}
	// The database counts too. It is usually the largest single thing in the
	// archive, and leaving it out of the total made "1.2 MiB of files" mean the
	// files that happen not to be the database — a number nobody asked for.
	if fi, err := os.Stat(dbSnapshot); err == nil {
		rep.Bytes += fi.Size()
	}
	// The folders are reached relative to an os.Root on the data dir, so even
	// projects/ itself being swapped for a link between the check and the walk
	// can't take the backup outside it.
	dataRoot, err := os.OpenRoot(dataDir)
	if err != nil {
		return err
	}
	defer dataRoot.Close()
	for _, dir := range dataDirEntries {
		if err := addTree(tw, dataRoot, dataDir, dir, rep); err != nil {
			return err
		}
	}
	if err := tw.Close(); err != nil {
		return err
	}
	return gz.Close()
}

// testHookWalkEntry, when set by a test, runs as the walk reaches each entry —
// the moment a racing process would swap something in.
var testHookWalkEntry func(root, rel string)

func addTree(tw *tar.Writer, dataRoot *os.Root, dataDir, prefix string, rep *Report) error {
	// Lstat, not Stat: projects/ itself may be the link (moved to a bigger
	// disk), and one whose disk is unplugged must be named too, not taken for
	// "nothing created yet".
	fi, err := dataRoot.Lstat(prefix)
	if errors.Is(err, fs.ErrNotExist) {
		return nil // nothing created yet
	}
	if err != nil {
		return err
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		rep.SkippedLinks = append(rep.SkippedLinks, prefix)
		return nil
	}
	if testHookWalkEntry != nil {
		testHookWalkEntry(dataDir, prefix)
	}
	root := filepath.Join(dataDir, prefix)
	// Walk and read through an os.Root: a link swapped in for a file or folder
	// after it was listed (by a container with the project mounted, say) can't
	// pull outside data into the archive.
	rt, err := dataRoot.OpenRoot(prefix)
	if err != nil {
		return err
	}
	defer rt.Close()
	// The folder itself goes in even when empty, so the archive says "this
	// install had an (empty) projects/" rather than nothing at all.
	if _, err := addOne(tw, nil, prefix, fi); err != nil {
		return err
	}
	return fs.WalkDir(rt.FS(), ".", func(rel string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		if testHookWalkEntry != nil {
			testHookWalkEntry(root, rel)
		}
		name := path.Join(prefix, rel)
		if d.Type()&fs.ModeSymlink != 0 {
			// Skipped, not stored. Walk never descends into a link, so its contents
			// were never in the archive — storing the link itself only made the
			// backup look complete. Naming it is the useful part: whoever pointed
			// projects/ at another disk has to back that up themselves.
			rep.SkippedLinks = append(rep.SkippedLinks, name)
			return nil
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		if fi.Mode().IsRegular() {
			rep.Bytes += fi.Size()
		}
		changed, err := addOne(tw, func() (io.ReadCloser, error) { return rt.Open(rel) }, name, fi)
		if changed {
			rep.ChangedFiles = append(rep.ChangedFiles, name)
		}
		return err
	})
}

func addFile(tw *tar.Writer, path, name string) error {
	fi, err := os.Lstat(path)
	if err != nil {
		return err
	}
	_, err = addOne(tw, func() (io.ReadCloser, error) { return os.Open(path) }, name, fi)
	return err
}

// addOne writes one regular file or directory entry.
// open reads the content of a regular file; fi is what the walk saw.
//
// A tar entry's size is fixed in its header before the content is written, but
// a file under projects/ can be a bind mount a running container keeps writing
// to. Copying it "in full" then failed the whole backup — archive/tar refuses
// more bytes than the header declared, and an entry left short breaks the next
// header (#395). The header now takes the size of the opened file, exactly that
// many bytes are written, and a file that changed meanwhile is reported via
// changed instead of aborting the backup.
func addOne(tw *tar.Writer, open func() (io.ReadCloser, error), name string, fi os.FileInfo) (changed bool, err error) {
	if !fi.Mode().IsRegular() && !fi.IsDir() {
		// Sockets, devices, fifos: nothing to restore. Symlinks are filtered out
		// by the caller, which records them in the report.
		return false, nil
	}
	var src io.ReadCloser
	if fi.Mode().IsRegular() {
		src, err = open()
		if err != nil {
			return false, err
		}
		defer src.Close()
		// The size as of opening, not as of the walk: closer to what is read.
		if st, ok := src.(interface{ Stat() (os.FileInfo, error) }); ok {
			if now, serr := st.Stat(); serr == nil && now.Mode().IsRegular() {
				fi = now
			}
		}
	}
	hdr, err := tar.FileInfoHeader(fi, "")
	if err != nil {
		return false, err
	}
	hdr.Name = name
	if fi.IsDir() && !strings.HasSuffix(hdr.Name, "/") {
		hdr.Name += "/"
	}
	// uid/gid are meaningless on the restore host and would leak the account the
	// server runs as.
	hdr.Uid, hdr.Gid, hdr.Uname, hdr.Gname = 0, 0, "", ""
	if err := tw.WriteHeader(hdr); err != nil {
		return false, err
	}
	if src == nil {
		return false, nil
	}
	n, err := io.CopyN(tw, src, hdr.Size)
	if errors.Is(err, io.EOF) {
		// Shrunk while reading: pad so the archive stays well-formed.
		if _, err := io.CopyN(tw, zeroReader{}, hdr.Size-n); err != nil {
			return true, err
		}
		return true, nil
	}
	if err != nil {
		return false, err
	}
	// Grown while reading: whatever is past the declared size is left out.
	var probe [1]byte
	if m, _ := src.Read(probe[:]); m > 0 {
		return true, nil
	}
	return false, nil
}

// zeroReader yields zero bytes forever.
type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}

// Restore unpacks an archive into dataDir. It refuses to write over an existing
// installation unless force is set, so a mistyped path can't destroy a running
// instance. The server must not be running: the database is replaced wholesale.
func Restore(archive, dataDir, pass string, force bool) error {
	_, err := RestoreWithReport(archive, dataDir, pass, force)
	return err
}

// RestoreReport says what a restore did with the installation it replaced.
type RestoreReport struct {
	// MovedAside is the folder the previous database, its -wal/-shm files and
	// project folders were moved into, or "" when there was nothing to move.
	MovedAside string
}

// sqliteSidecars are the files SQLite keeps next to the database. A leftover
// -wal from a crashed server is replayed onto whatever database file it finds
// on the next open, without checking that it belongs to it — so a restored
// database next to an old -wal silently opens as the OLD data (#385).
var sqliteSidecars = []string{"-wal", "-shm", "-journal"}

// RestoreWithReport is Restore that also reports where the replaced
// installation went.
//
// The archive is first unpacked into a staging folder inside dataDir. Only once
// that succeeded is anything of the old installation touched: its database,
// the database's -wal/-shm files and every top-level folder the archive brings
// (projects/, project-templates/, project-revisions/) are moved into a
// pre-restore-<time> folder, and the staged copies take their place. Nothing is
// deleted, a corrupt archive leaves the installation as it was, and no file of
// an old project can end up inside a restored one (the old folder is replaced,
// not merged into).
func RestoreWithReport(archive, dataDir, pass string, force bool) (*RestoreReport, error) {
	f, err := os.Open(archive)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	encrypted, ferr := passphrase.ReadFlag(f, magic)
	if ferr != nil {
		return nil, ErrNotABackup
	}
	if encrypted && pass == "" {
		return nil, ErrPassphraseRequired
	}

	if err := checkTarget(dataDir, force); err != nil {
		return nil, err
	}

	var payload io.Reader = f
	if encrypted {
		plain, derr := passphrase.OpenFrom(f, magic, pass)
		if derr != nil {
			return nil, derr
		}
		payload = strings.NewReader(string(plain))
	}
	staging, err := os.MkdirTemp(dataDir, ".restore-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(staging)
	if err := extract(payload, staging); err != nil {
		return nil, err
	}
	// Nothing of the old installation is touched until the archive has proved
	// complete: a backup without a usable database would otherwise replace the
	// projects and leave the old database in place.
	if err := checkStagedDB(staging); err != nil {
		return nil, err
	}
	if err := syncTree(staging); err != nil {
		return nil, fmt.Errorf("backup: cannot flush the unpacked archive to disk: %w", err)
	}
	return swapIn(dataDir, staging)
}

// checkStagedDB refuses a staging folder without a readable database.
func checkStagedDB(staging string) error {
	p := filepath.Join(staging, dbFileName)
	fi, err := os.Lstat(p)
	if errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("backup: the archive has no %s, so it is not a complete backup — nothing was changed", dbFileName)
	}
	if err != nil {
		return err
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("backup: %s in the archive is not a regular file — nothing was changed", dbFileName)
	}
	if err := validateDB(p); err != nil {
		return fmt.Errorf("backup: the database in the archive is unreadable — nothing was changed: %w", err)
	}
	// A backup never carries them (Create writes one VACUUM INTO copy). One in
	// the archive would go in unchecked — the check above opens the database
	// immutable, past any -wal — and SQLite would replay it on the next open.
	for _, suf := range sqliteSidecars {
		if _, err := os.Lstat(p + suf); err == nil {
			return fmt.Errorf("backup: the archive carries %s, which no backup contains — nothing was changed", dbFileName+suf)
		} else if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return nil
}

// validateDB checks a database file; tests whose fixtures are not real SQLite
// files swap it.
var validateDB = sqliteIntegrityCheck

var sqliteHeader = []byte("SQLite format 3\x00")

// sqliteIntegrityCheck opens path read-only and runs PRAGMA integrity_check.
// A backup database is small and this runs once per restore, so the full
// check (quick_check skips index-versus-table consistency) is affordable.
func sqliteIntegrityCheck(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	head := make([]byte, len(sqliteHeader))
	_, err = io.ReadFull(f, head)
	f.Close()
	if err != nil || !bytes.Equal(head, sqliteHeader) {
		return errors.New("not an SQLite database")
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	slash := filepath.ToSlash(abs)
	if !strings.HasPrefix(slash, "/") {
		slash = "/" + slash // C:/... on Windows
	}
	// immutable: nothing else has this file open, and the check must not
	// create -wal/-shm files next to it.
	dsn := (&url.URL{Scheme: "file", Path: slash, RawQuery: "mode=ro&immutable=1"}).String()
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return err
	}
	defer db.Close()
	rows, err := db.Query(`PRAGMA integrity_check`)
	if err != nil {
		return err
	}
	defer rows.Close()
	var problems []string
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			return err
		}
		if line != "ok" {
			problems = append(problems, line)
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if len(problems) > 0 {
		return fmt.Errorf("integrity_check: %s", strings.Join(problems, "; "))
	}
	return nil
}

// syncFile and syncDir flush to disk; a test swaps them to check the order.
var (
	syncFile = func(f *os.File) error { return f.Sync() }
	syncDir  = syncDirOS
)

// syncDirOS makes a directory's entries (creations, renames, removals)
// durable. Windows has no directory fsync, and some filesystems refuse it.
func syncDirOS(dir string) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	if err := d.Sync(); err != nil && !errors.Is(err, syscall.EINVAL) && !errors.Is(err, errors.ErrUnsupported) {
		return err
	}
	return nil
}

// syncTree flushes every directory under root (extract already synced the
// files), so the staged copy is on disk before it replaces anything.
func syncTree(root string) error {
	return filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return syncDir(p)
		}
		return nil
	})
}

// swapIn replaces the installation in dataDir with the one unpacked in staging.
//
// It is all or nothing: if any step fails, everything already moved is put back
// where it was and the error says so. Only if putting back fails too does the
// report name the pre-restore folder, so the operator can finish by hand.
func swapIn(dataDir, staging string) (*RestoreReport, error) {
	entries, err := os.ReadDir(staging)
	if err != nil {
		return nil, err
	}
	// What the old installation must give up: every top-level name the archive
	// brings, the database's sidecars, and every data folder whether or not the
	// archive has it. A backup whose projects/ was empty, a link, or (in an older
	// format) missing altogether must still not leave the old folder behind for
	// the restored database to find (#385).
	seen := map[string]bool{}
	var old []string
	add := func(n string) {
		if !seen[n] {
			seen[n] = true
			old = append(old, n)
		}
	}
	for _, e := range entries {
		add(e.Name())
	}
	for _, d := range dataDirEntries {
		add(d)
	}
	// The database by its configured name, not whatever the archive calls it.
	add(dbFileName)
	for _, suf := range sqliteSidecars {
		add(dbFileName + suf)
	}

	rep := &RestoreReport{}
	var asideMoved, swappedIn []string
	// undo puts everything back; it reports whether that fully worked. The
	// marker goes only once the reverse moves are on disk.
	undo := func() bool {
		ok := true
		for i := len(swappedIn) - 1; i >= 0; i-- {
			n := swappedIn[i]
			if err := rename(filepath.Join(dataDir, n), filepath.Join(staging, n)); err != nil {
				ok = false
			}
		}
		for i := len(asideMoved) - 1; i >= 0; i-- {
			n := asideMoved[i]
			if err := rename(filepath.Join(rep.MovedAside, n), filepath.Join(dataDir, n)); err != nil {
				ok = false
			}
		}
		if !ok {
			return false
		}
		for _, d := range []string{rep.MovedAside, staging, dataDir} {
			if err := syncDir(d); err != nil {
				return false // the marker stays: the put-back may not be on disk
			}
		}
		_ = os.Remove(rep.MovedAside)
		rep.MovedAside = ""
		_ = os.Remove(filepath.Join(dataDir, RestoreMarker))
		_ = syncDir(dataDir)
		return true
	}
	fail := func(err error) (*RestoreReport, error) {
		if undo() {
			return rep, fmt.Errorf("%w — nothing was changed", err)
		}
		return rep, fmt.Errorf("%w — and putting the previous installation back failed too: what could not be moved back is in %s", err, rep.MovedAside)
	}

	// The marker goes down, durably, before the first change to the data dir
	// — also when there is nothing to move aside. Restoring into an empty dir
	// installs the database before the project folders; a crash in between
	// would otherwise leave a half installation the server opens.
	aside, err := os.MkdirTemp(dataDir, "pre-restore-"+time.Now().UTC().Format("20060102-150405")+"-")
	if err != nil {
		return nil, fmt.Errorf("backup: cannot create a folder for the replaced installation: %w", err)
	}
	rep.MovedAside = aside
	if err := writeRestoreMarker(dataDir, aside); err != nil {
		_ = os.Remove(filepath.Join(dataDir, RestoreMarker))
		_ = os.Remove(aside)
		rep.MovedAside = ""
		return nil, fmt.Errorf("backup: cannot write %s: %w", RestoreMarker, err)
	}

	for _, name := range old {
		if _, err := os.Lstat(filepath.Join(dataDir, name)); errors.Is(err, fs.ErrNotExist) {
			continue
		} else if err != nil {
			return fail(err)
		}
		// Rename moves a symlink itself, never what it points at, and fails on a
		// mount point — in both cases the old data stays where it is.
		if err := rename(filepath.Join(dataDir, name), filepath.Join(rep.MovedAside, name)); err != nil {
			return fail(fmt.Errorf("backup: cannot move the existing %s aside (is it a mount point?) — move it away yourself or restore into an empty data dir: %w", name, err))
		}
		asideMoved = append(asideMoved, name)
	}
	// The marker on disk must never claim less than what was moved: flush
	// the moves before the new installation starts arriving.
	if len(asideMoved) > 0 {
		if err := syncDir(rep.MovedAside); err != nil {
			return fail(fmt.Errorf("backup: cannot flush %s to disk: %w", rep.MovedAside, err))
		}
		if err := syncDir(dataDir); err != nil {
			return fail(fmt.Errorf("backup: cannot flush %s to disk: %w", dataDir, err))
		}
	}
	for _, e := range entries {
		if err := rename(filepath.Join(staging, e.Name()), filepath.Join(dataDir, e.Name())); err != nil {
			return fail(fmt.Errorf("backup: restoring %s: %w", e.Name(), err))
		}
		swappedIn = append(swappedIn, e.Name())
	}
	// A restore run as root over an install owned by the service account would
	// otherwise leave root-owned 0700 folders the server can't write to.
	for _, e := range entries {
		from := dataDir
		if seen[e.Name()] {
			if _, err := os.Lstat(filepath.Join(rep.MovedAside, e.Name())); err == nil {
				from = filepath.Join(rep.MovedAside, e.Name())
			}
		}
		inheritOwnership(from, filepath.Join(dataDir, e.Name()), from != dataDir)
	}
	// Only a swap that is on disk may drop the marker; if the flush fails the
	// marker stays and the server refuses to start until someone looks.
	if err := syncDir(dataDir); err != nil {
		return rep, fmt.Errorf("backup: restored, but cannot flush %s to disk, so %s is kept — check the disk, then delete it: %w", dataDir, RestoreMarker, err)
	}
	if err := os.Remove(filepath.Join(dataDir, RestoreMarker)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return rep, fmt.Errorf("backup: restored, but cannot remove %s — delete it before starting the server: %w", RestoreMarker, err)
	}
	if len(asideMoved) == 0 {
		_ = os.Remove(rep.MovedAside) // nothing was replaced
		rep.MovedAside = ""
	}
	// Losing this removal to a crash only brings the marker back, which is the
	// safe direction (the server refuses and explains), so a failure is ignored.
	_ = syncDir(dataDir)
	return rep, nil
}

// RestoreMarker is written into the data dir while a restore swaps the old
// installation out and the new one in, and holds the folder the old one was
// moved to. A crash in between leaves it behind, so the server can refuse to
// start on a half-swapped data dir instead of opening a missing database.
const RestoreMarker = "RESTORE-IN-PROGRESS"

// CheckInterruptedRestore reports a restore that never finished in dataDir.
func CheckInterruptedRestore(dataDir string) error {
	marker := filepath.Join(dataDir, RestoreMarker)
	b, err := os.ReadFile(marker)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("backup: cannot read %s: %w", marker, err)
	}
	aside := strings.TrimSpace(string(b))
	if ents, err := os.ReadDir(aside); err == nil && len(ents) == 0 {
		return fmt.Errorf("a restore into %s was interrupted and did not finish; the data dir held no previous installation, so it may hold part of the restored one.\n"+
			"  To finish it: delete %s and the empty %s, then run the restore again with --force",
			dataDir, marker, aside)
	}
	return fmt.Errorf("a restore into %s was interrupted and did not finish; the previous installation was moved to %s.\n"+
		"  To undo it: move everything from %s back into %s (replacing what is there), then delete %s.\n"+
		"  To finish it: delete %s and run the restore again with --force; the previous installation stays in %s until you delete it",
		dataDir, aside, aside, dataDir, marker, marker, aside)
}

func writeRestoreMarker(dataDir, aside string) error {
	f, err := os.OpenFile(filepath.Join(dataDir, RestoreMarker), os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.WriteString(aside + "\n"); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	// The marker and the pre-restore folder must both be on disk before the
	// first move; the caller removes the marker if this fails.
	return syncDir(dataDir)
}

// rename is os.Rename; a test swaps it to inject a failure mid-swap.
var rename = os.Rename

// checkTarget refuses to clobber an existing installation without --force.
func checkTarget(dataDir string, force bool) error {
	if err := CheckInterruptedRestore(dataDir); err != nil {
		return err
	}
	if force {
		return os.MkdirAll(dataDir, 0o700)
	}
	if _, err := os.Stat(filepath.Join(dataDir, dbFileName)); err == nil {
		return fmt.Errorf("backup: %s already contains an installation — stop the server and pass --force to overwrite it", dataDir)
	}
	return os.MkdirAll(dataDir, 0o700)
}

// extract unpacks the tar.gz into dataDir, jailing every path inside it. A backup
// is normally your own file, but it may have travelled — so a crafted archive
// must not be able to write outside the data dir (the classic "tar slip").
func extract(r io.Reader, dataDir string) error {
	gz, err := gzip.NewReader(r)
	if err != nil {
		return fmt.Errorf("backup: unreadable payload (wrong passphrase?): %w", err)
	}
	defer gz.Close()
	root, err := filepath.Abs(dataDir)
	if err != nil {
		return err
	}
	// Every write goes through an os.Root on the data dir: safeJoin turns away
	// names that escape lexically, the Root refuses anything that would leave
	// the dir through a symlink already there (a --force restore over an
	// existing install). Joined, nothing in the archive lands outside.
	rt, err := os.OpenRoot(root)
	if err != nil {
		return err
	}
	defer rt.Close()
	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			// The tar end marker is not the end of the stream. Read on to the
			// gzip footer, which is where the CRC and length are checked: an
			// archive cut or damaged after the last entry must not pass.
			if _, err := io.Copy(io.Discard, gz); err != nil {
				return fmt.Errorf("backup: corrupt archive: %w", err)
			}
			return nil
		}
		if err != nil {
			return fmt.Errorf("backup: corrupt archive: %w", err)
		}
		dest, err := safeJoin(root, hdr.Name)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, dest)
		if err != nil {
			return err
		}
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := rt.MkdirAll(rel, 0o700); err != nil {
				return err
			}
		case tar.TypeSymlink:
			// Refused outright. Backups no longer contain symlinks — they are
			// skipped and reported at creation — so one here is either from an
			// older archive or from someone crafting it. Either way a symlink is a
			// write path: restoring one and then writing "through" it is how an
			// archive escapes the data dir, and the cheapest way not to have that
			// class of bug is not to create links at all.
			return fmt.Errorf("backup: refusing symlink entry %q → %q: backups do not carry symlinks", hdr.Name, hdr.Linkname)
		case tar.TypeReg:
			if err := rt.MkdirAll(filepath.Dir(rel), 0o700); err != nil {
				return err
			}
			out, err := rt.OpenFile(rel, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, os.FileMode(hdr.Mode)&0o777)
			if err != nil {
				return err
			}
			if _, err := io.Copy(out, tr); err != nil {
				out.Close()
				return err
			}
			if err := syncFile(out); err != nil {
				out.Close()
				return err
			}
			if err := out.Close(); err != nil {
				return err
			}
		default:
			// Ignore anything else rather than trying to recreate it.
		}
	}
}

// safeJoin resolves name under root and fails if it would escape.
func safeJoin(root, name string) (string, error) {
	clean := filepath.Clean(filepath.Join(root, filepath.FromSlash(name)))
	if clean != root && !strings.HasPrefix(clean, root+string(filepath.Separator)) {
		return "", fmt.Errorf("backup: refusing entry %q which escapes the data dir", name)
	}
	return clean, nil
}

// --- small helpers ---------------------------------------------------------

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	defer out.Close()
	_, err = io.Copy(out, in)
	return err
}

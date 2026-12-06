package docker

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"strconv"
	"strings"

	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
)

// maxExtractBytes caps the total uncompressed output of every branch, so a
// small archive can't expand into an unbounded write (zip/gzip bomb).
const maxExtractBytes = 512 << 20 // 512 MiB

// errArchiveTooBig is what a caller sees when an upload expands past the cap.
var errArchiveTooBig = fmt.Errorf("archive expands beyond the %d MiB limit", maxExtractBytes>>20)

// cappedReader bounds how much a stream may yield, failing loudly at the limit
// rather than truncating — a half-extracted archive silently missing its tail is
// worse than a refusal, because it looks like it worked.
func cappedReader(r io.Reader) io.Reader {
	return &limitReader{r: io.LimitReader(r, maxExtractBytes+1)}
}

type limitReader struct {
	r io.Reader
	n int64
}

func (l *limitReader) Read(p []byte) (int, error) {
	n, err := l.r.Read(p)
	l.n += int64(n)
	if l.n > maxExtractBytes {
		return n, errArchiveTooBig
	}
	return n, err
}

// archiveEntryName sanitises a zip entry path: it must be a relative path that
// stays within the destination. Returns the cleaned name and false if the entry
// should be skipped (absolute path, or a ".." escape — zip-slip).
func archiveEntryName(name string) (string, bool) {
	name = strings.TrimSpace(strings.ReplaceAll(name, "\\", "/"))
	if name == "" || path.IsAbs(name) {
		return "", false
	}
	clean := path.Clean(name)
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") {
		return "", false
	}
	return clean, true
}

// FileEntry is one item in a container directory listing.
type FileEntry struct {
	Name   string `json:"name"`
	IsDir  bool   `json:"isDir"`
	IsLink bool   `json:"isLink"`
	Size   int64  `json:"size"`
	Mode   string `json:"mode"`
	Target string `json:"target,omitempty"` // symlink target
}

// execCapture runs a one-shot command in the container and returns its stdout,
// stderr and exit code. Used for filesystem operations the Docker API does not
// expose directly (listing, deleting). Requires the command to exist in the
// image (e.g. busybox/coreutils `ls`, `rm`).
func execCapture(ctx context.Context, cli *client.Client, id string, cmd []string) (string, string, int, error) {
	created, err := cli.ExecCreate(ctx, id, client.ExecCreateOptions{
		Cmd: cmd, AttachStdout: true, AttachStderr: true,
	})
	if err != nil {
		return "", "", 0, err
	}
	att, err := cli.ExecAttach(ctx, created.ID, client.ExecAttachOptions{})
	if err != nil {
		return "", "", 0, err
	}
	defer att.Close()

	var stdout, stderr bytes.Buffer
	if _, err := stdcopy.StdCopy(&stdout, &stderr, att.Reader); err != nil {
		return "", "", 0, err
	}
	insp, err := cli.ExecInspect(ctx, created.ID, client.ExecInspectOptions{})
	if err != nil {
		return stdout.String(), stderr.String(), 0, err
	}
	return stdout.String(), stderr.String(), insp.ExitCode, nil
}

// ListPath lists one directory level inside a container by running `ls`. It is
// shell-independent (direct argv) but needs an `ls` binary in the image.
func (m *Manager) ListPath(ctx context.Context, hostID int64, id, path string) ([]FileEntry, error) {
	cli, err := m.Client(ctx, hostID)
	if err != nil {
		return nil, err
	}
	if path == "" {
		path = "/"
	}
	stdout, stderr, code, err := execCapture(ctx, cli, id, []string{"ls", "-lAp", path})
	if err != nil {
		return nil, err
	}
	if code != 0 {
		msg := strings.TrimSpace(stderr)
		if msg == "" {
			msg = "cannot list directory (is `ls` present in the image?)"
		}
		return nil, fmt.Errorf("%s", msg)
	}
	return parseLsLong(stdout), nil
}

// parseLsLong parses `ls -lAp` output. Columns: mode nlink owner group size
// <date…> name, where -p suffixes directories with '/'. Names with spaces are
// preserved by joining the trailing tokens.
func parseLsLong(out string) []FileEntry {
	var entries []FileEntry
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimRight(line, "\r")
		if line == "" || strings.HasPrefix(line, "total ") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 9 {
			continue
		}
		mode := fields[0]
		size, _ := strconv.ParseInt(fields[4], 10, 64)
		name := strings.Join(fields[8:], " ")

		e := FileEntry{Mode: mode, Size: size}
		switch mode[0] {
		case 'd':
			e.IsDir = true
		case 'l':
			e.IsLink = true
			if i := strings.Index(name, " -> "); i >= 0 {
				e.Target = name[i+4:]
				name = name[:i]
			}
		}
		// -p appends '/' to directory names.
		if strings.HasSuffix(name, "/") {
			e.IsDir = true
			name = strings.TrimSuffix(name, "/")
		}
		if name == "" {
			continue
		}
		e.Name = name
		entries = append(entries, e)
	}
	return entries
}

// CopyFrom streams a path out of a container as a TAR archive along with its
// stat (so the caller can tell a file from a directory). Caller closes the reader.
func (m *Manager) CopyFrom(ctx context.Context, hostID int64, id, path string) (io.ReadCloser, container.PathStat, error) {
	cli, err := m.Client(ctx, hostID)
	if err != nil {
		return nil, container.PathStat{}, err
	}
	res, err := cli.CopyFromContainer(ctx, id, client.CopyFromContainerOptions{SourcePath: path})
	if err != nil {
		return nil, container.PathStat{}, err
	}
	return res.Content, res.Stat, nil
}

// CopyTo writes a TAR archive into the container at destDir.
func (m *Manager) CopyTo(ctx context.Context, hostID int64, id, destDir string, content io.Reader) error {
	cli, err := m.Client(ctx, hostID)
	if err != nil {
		return err
	}
	return copyToContainer(ctx, cli, id, destDir, content)
}

// MakeDir creates a directory inside the container (mkdir -p).
func (m *Manager) MakeDir(ctx context.Context, hostID int64, id, path string) error {
	cli, err := m.Client(ctx, hostID)
	if err != nil {
		return err
	}
	_, stderr, code, err := execCapture(ctx, cli, id, []string{"mkdir", "-p", path})
	if err != nil {
		return err
	}
	if code != 0 {
		msg := strings.TrimSpace(stderr)
		if msg == "" {
			msg = "could not create directory"
		}
		return fmt.Errorf("%s", msg)
	}
	return nil
}

// UploadExtract streams an archive into destDir, extracting it. The Docker
// CopyToContainer API takes a TAR and untars it (jailing traversal), so we
// convert the upload to a TAR stream based on its extension.
func (m *Manager) UploadExtract(ctx context.Context, hostID int64, id, destDir, filename string, body io.Reader) error {
	cli, err := m.Client(ctx, hostID)
	if err != nil {
		return err
	}
	lower := strings.ToLower(filename)
	switch {
	case strings.HasSuffix(lower, ".tar"):
		return copyToContainer(ctx, cli, id, destDir, cappedReader(body))

	case strings.HasSuffix(lower, ".tar.gz"), strings.HasSuffix(lower, ".tgz"):
		gz, err := gzip.NewReader(body)
		if err != nil {
			return fmt.Errorf("not a valid gzip archive: %w", err)
		}
		defer gz.Close()
		// Capped on the DECOMPRESSED side. The upload itself is bounded, but gzip
		// of a repetitive payload expands ~1000×, so ~10 MiB on the wire becomes
		// ~10 GiB written into the container — i.e. onto the host's filesystem,
		// where it fills the disk out from under every other container on it.
		// The zip branch has always been capped this way; this one wasn't, while
		// the comment on maxExtractBytes claimed both were.
		return copyToContainer(ctx, cli, id, destDir, cappedReader(gz))

	case strings.HasSuffix(lower, ".zip"):
		tr, err := zipToTar(body)
		if err != nil {
			return err
		}
		defer tr.Close()
		return copyToContainer(ctx, cli, id, destDir, tr)

	default:
		return fmt.Errorf("unsupported archive (use .zip, .tar, .tar.gz or .tgz)")
	}
}

// MaxArchiveUploadBytes caps the compressed archive uploaded for Extract
// (docs/limits.md: 4 GiB). The HTTP handlers bound the body with it too; the
// decompressed output stays capped at maxExtractBytes. A var so tests can
// lower it.
var MaxArchiveUploadBytes int64 = 4 << 30

// ErrArchiveTooLarge is returned when an Extract upload is over
// MaxArchiveUploadBytes.
var ErrArchiveTooLarge = errors.New("archive is larger than the upload limit")

// ArchiveTooLargeMessage is the operator-facing text for ErrArchiveTooLarge.
func ArchiveTooLargeMessage() string {
	if MaxArchiveUploadBytes >= 1<<20 {
		return fmt.Sprintf("archive is larger than the %d MiB limit", MaxArchiveUploadBytes>>20)
	}
	return fmt.Sprintf("archive is larger than the %d KiB limit", MaxArchiveUploadBytes>>10)
}

// MaxZipEntries and maxZipDirectoryBytes bound a zip's central directory
// (docs/limits.md). Vars so tests can lower them.
var (
	MaxZipEntries        uint64 = 100_000
	maxZipDirectoryBytes uint64 = 64 << 20
)

// ErrArchiveTooManyEntries is returned for a zip whose directory is over
// MaxZipEntries entries or maxZipDirectoryBytes.
var ErrArchiveTooManyEntries = errors.New("archive has too many entries")

// checkZipDirectory reads the entry count and directory size from the zip's
// end record (zip64 when the classic fields overflow) and refuses a directory
// over the limits. A file without a readable end record is left for
// zip.NewReader to reject.
func checkZipDirectory(r io.ReaderAt, size int64) error {
	const (
		endLen         = 22
		zip64LocLen    = 20
		zip64EndLen    = 56
		endSig         = 0x06054b50
		zip64LocSig    = 0x07064b50
		zip64EndSig    = 0x06064b50
		maxCommentSize = 0xFFFF
	)
	tail := int64(endLen + maxCommentSize)
	if tail > size {
		tail = size
	}
	buf := make([]byte, tail)
	if _, err := r.ReadAt(buf, size-tail); err != nil && err != io.EOF {
		return err
	}
	at := -1
	for i := len(buf) - endLen; i >= 0; i-- {
		if binary.LittleEndian.Uint32(buf[i:]) == endSig {
			at = i
			break
		}
	}
	if at < 0 {
		return nil
	}
	end := buf[at:]
	entries := uint64(binary.LittleEndian.Uint16(end[10:]))
	dirSize := uint64(binary.LittleEndian.Uint32(end[12:]))
	if entries == 0xFFFF || dirSize == 0xFFFFFFFF || binary.LittleEndian.Uint32(end[16:]) == 0xFFFFFFFF {
		endOff := size - tail + int64(at)
		if endOff >= zip64LocLen {
			loc := make([]byte, zip64LocLen)
			if _, err := r.ReadAt(loc, endOff-zip64LocLen); err == nil && binary.LittleEndian.Uint32(loc) == zip64LocSig {
				off := binary.LittleEndian.Uint64(loc[8:])
				rec := make([]byte, zip64EndLen)
				if off <= uint64(size-zip64EndLen) {
					if _, err := r.ReadAt(rec, int64(off)); err == nil && binary.LittleEndian.Uint32(rec) == zip64EndSig {
						entries = binary.LittleEndian.Uint64(rec[32:])
						dirSize = binary.LittleEndian.Uint64(rec[40:])
					}
				}
			}
		}
	}
	if entries > MaxZipEntries {
		return fmt.Errorf("%w: %d entries, the limit is %d", ErrArchiveTooManyEntries, entries, MaxZipEntries)
	}
	if dirSize > maxZipDirectoryBytes {
		return fmt.Errorf("%w: its directory is %d MiB, the limit is %d MiB", ErrArchiveTooManyEntries, dirSize>>20, maxZipDirectoryBytes>>20)
	}
	return nil
}

// zipToTar converts an uploaded .zip into a TAR stream for CopyToContainer.
//
// A zip needs random access (its directory is at the end), so it has to be
// stored first. It used to be read into memory — up to 512 MiB of heap per
// upload, about twice that while the slice grew, so a few concurrent extracts
// could OOM the server — and anything over 512 MiB was cut off and reported as
// "not a valid .zip archive", although 4 GiB was the documented limit (#390).
// It is now spooled to an unlinked temp file, like plain uploads.
func zipToTar(body io.Reader) (io.ReadCloser, error) {
	spool, err := os.CreateTemp("", "dc-extract-*.zip")
	if err != nil {
		return nil, err
	}
	// Unlinked at once: the descriptor keeps the data, and nothing is left
	// behind if the process dies.
	_ = os.Remove(spool.Name())
	size, err := io.Copy(spool, io.LimitReader(body, MaxArchiveUploadBytes+1))
	if err != nil {
		spool.Close()
		return nil, err
	}
	if size > MaxArchiveUploadBytes {
		spool.Close()
		return nil, fmt.Errorf("%w: %s", ErrArchiveTooLarge, ArchiveTooLargeMessage())
	}
	// zip.NewReader allocates a record for every entry of the central
	// directory before returning, and empty files and folders cost nothing
	// against maxExtractBytes — so the directory is sized up first.
	if err := checkZipDirectory(spool, size); err != nil {
		spool.Close()
		return nil, err
	}
	zr, err := zip.NewReader(spool, size)
	if err != nil {
		spool.Close()
		return nil, fmt.Errorf("not a valid .zip archive: %w", err)
	}
	pr, pw := io.Pipe()
	go func() {
		defer spool.Close()
		tw := tar.NewWriter(pw)
		var written int64
		for _, f := range zr.File {
			name, ok := archiveEntryName(f.Name)
			if !ok {
				continue // zip-slip / absolute path
			}
			fi := f.FileInfo()
			// Only regular files and directories — skip symlinks, devices, etc.
			if !fi.IsDir() && !fi.Mode().IsRegular() {
				continue
			}
			if !fi.IsDir() {
				// Reject before adding so a bogus declared size can't overflow
				// int64 and bypass the cap (uint64 compare against the budget).
				if f.UncompressedSize64 > uint64(maxExtractBytes-written) {
					pw.CloseWithError(errors.New("archive expands beyond the size limit (possible zip bomb)"))
					return
				}
			}
			hdr, err := tar.FileInfoHeader(fi, "")
			if err != nil {
				pw.CloseWithError(err)
				return
			}
			hdr.Name = name // cleaned relative path
			if err := tw.WriteHeader(hdr); err != nil {
				pw.CloseWithError(err)
				return
			}
			if !fi.IsDir() {
				rc, err := f.Open()
				if err != nil {
					pw.CloseWithError(err)
					return
				}
				// Bound the copy by the declared size (the tar header) and by
				// the *actual* bytes written — never an unbounded io.Copy.
				n, err := io.Copy(tw, io.LimitReader(rc, int64(f.UncompressedSize64)))
				rc.Close()
				if err != nil {
					pw.CloseWithError(err)
					return
				}
				written += n
			}
		}
		pw.CloseWithError(tw.Close())
	}()
	return pr, nil
}

// DeletePath removes a path inside the container (rm -rf).
func (m *Manager) DeletePath(ctx context.Context, hostID int64, id, path string) error {
	cli, err := m.Client(ctx, hostID)
	if err != nil {
		return err
	}
	_, stderr, code, err := execCapture(ctx, cli, id, []string{"rm", "-rf", path})
	if err != nil {
		return err
	}
	if code != 0 {
		msg := strings.TrimSpace(stderr)
		if msg == "" {
			msg = "delete failed"
		}
		return fmt.Errorf("%s", msg)
	}
	return nil
}

// copyToContainer writes a TAR stream into the container at destDir.
func copyToContainer(ctx context.Context, cli *client.Client, id, destDir string, content io.Reader) error {
	_, err := cli.CopyToContainer(ctx, id, client.CopyToContainerOptions{DestinationPath: destDir, Content: content})
	return err
}

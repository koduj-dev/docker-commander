package docker

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"errors"
	"io"
	"strings"
	"testing"
)

func buildZip(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, content := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(w, content); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func tarEntries(t *testing.T, r io.Reader) map[string]string {
	t.Helper()
	got := map[string]string{}
	tr := tar.NewReader(r)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return got
		}
		if err != nil {
			t.Fatalf("tar: %v", err)
		}
		b, _ := io.ReadAll(tr)
		got[h.Name] = string(b)
	}
}

func TestZipToTarConvertsAndJails(t *testing.T) {
	z := buildZip(t, map[string]string{
		"site/index.html": "<h1>hi</h1>",
		"../escape.txt":   "nope",
	})
	rc, err := zipToTar(bytes.NewReader(z))
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()
	got := tarEntries(t, rc)
	if got["site/index.html"] != "<h1>hi</h1>" {
		t.Errorf("entries: %v", got)
	}
	for name := range got {
		if strings.Contains(name, "..") {
			t.Errorf("SECURITY: escaping entry %q made it into the tar", name)
		}
	}
}

// #390: a zip over the compressed limit must be refused as too large, not cut
// off and then misreported as "not a valid .zip archive".
func TestZipToTarRefusesAnOversizedUploadByName(t *testing.T) {
	old := MaxArchiveUploadBytes
	MaxArchiveUploadBytes = 1 << 10
	t.Cleanup(func() { MaxArchiveUploadBytes = old })
	z := buildZip(t, map[string]string{"big.bin": strings.Repeat("x", 4<<10)})
	big := append(bytes.Repeat([]byte{0}, 2<<10), z...) // compressed size well over 1 KiB
	_, err := zipToTar(bytes.NewReader(big))
	if !errors.Is(err, ErrArchiveTooLarge) || !strings.Contains(err.Error(), "larger than") {
		t.Fatalf("want a size error, got %v", err)
	}
}

// #390: the compressed upload was buffered in memory and truncated at the
// 512 MiB decompression cap, so a valid zip whose file is larger than that on
// disk (here: prepended data, which archive/zip skips) was rejected. Writes
// ~520 MiB to a temp file, so not under -short.
func TestZipToTarAcceptsAnUploadLargerThanTheOldMemoryCap(t *testing.T) {
	if testing.Short() {
		t.Skip("writes ~520 MiB to a temp file")
	}
	z := buildZip(t, map[string]string{"a.txt": "ok"})
	body := io.MultiReader(io.LimitReader(zeroes{}, maxExtractBytes+8<<20), bytes.NewReader(z))
	rc, err := zipToTar(body)
	if err != nil {
		t.Fatalf("a valid zip over 512 MiB compressed was refused: %v", err)
	}
	defer rc.Close()
	if got := tarEntries(t, rc); got["a.txt"] != "ok" {
		t.Errorf("entries: %v", got)
	}
}

type zeroes struct{}

func (zeroes) Read(p []byte) (int, error) { clear(p); return len(p), nil }

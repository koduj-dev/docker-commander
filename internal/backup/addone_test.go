package backup

import (
	"archive/tar"
	"bytes"
	"io"
	"os"
	"strings"
	"testing"
	"time"
)

// fakeInfo is the FileInfo the walk saw: a regular file of a given size.
type fakeInfo struct{ size int64 }

func (f fakeInfo) Name() string       { return "f" }
func (f fakeInfo) Size() int64        { return f.size }
func (f fakeInfo) Mode() os.FileMode  { return 0o644 }
func (f fakeInfo) ModTime() time.Time { return time.Unix(0, 0) }
func (f fakeInfo) IsDir() bool        { return false }
func (f fakeInfo) Sys() any           { return nil }

// #395: a file under projects/ that a running container writes to can change
// size between the header and the copy. That aborted the whole backup with
// "write too long" (grown) or "missed writing N bytes" (shrunk).
func TestAddOneSurvivesAFileChangingSize(t *testing.T) {
	cases := []struct {
		name     string
		declared int64
		content  string
		want     string
	}{
		{"grown", 5, "0123456789", "01234"},
		{"shrunk", 6, "abc", "abc\x00\x00\x00"},
		{"unchanged", 3, "xyz", "xyz"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var buf bytes.Buffer
			tw := tar.NewWriter(&buf)
			open := func() (io.ReadCloser, error) { return io.NopCloser(strings.NewReader(c.content)), nil }
			changed, err := addOne(tw, open, "projects/p/log", fakeInfo{c.declared})
			if err != nil {
				t.Fatalf("addOne: %v", err)
			}
			if changed != (c.name != "unchanged") {
				t.Errorf("changed = %v", changed)
			}
			// The next entry must still be writable: a short entry used to break it.
			if _, err := addOne(tw, func() (io.ReadCloser, error) { return io.NopCloser(strings.NewReader("ok")), nil }, "projects/p/next", fakeInfo{2}); err != nil {
				t.Fatalf("the entry after a changed file: %v", err)
			}
			if err := tw.Close(); err != nil {
				t.Fatal(err)
			}
			tr := tar.NewReader(&buf)
			if _, err := tr.Next(); err != nil {
				t.Fatal(err)
			}
			got, _ := io.ReadAll(tr)
			if string(got) != c.want {
				t.Errorf("stored %q, want %q", got, c.want)
			}
			if h, err := tr.Next(); err != nil || h.Name != "projects/p/next" {
				t.Fatalf("archive broken after the changed file: %v", err)
			}
		})
	}
}

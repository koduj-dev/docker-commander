package api

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/koduj-dev/docker-commander/internal/config"
	"github.com/koduj-dev/docker-commander/internal/docker"
	"github.com/koduj-dev/docker-commander/internal/store"
)

// #390: an Extract upload over the archive limit must come back as a 413 that
// names the limit. Before, the request body limit equalled the zip spool's own
// limit and fired first, so the clear message was unreachable and the client
// got "http: request body too large" inside a 200.
func TestExtractOverTheArchiveLimitIs413(t *testing.T) {
	old := docker.MaxArchiveUploadBytes
	docker.MaxArchiveUploadBytes = 1 << 10
	t.Cleanup(func() { docker.MaxArchiveUploadBytes = old })

	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	if err := st.EnsureLocalHost(context.Background()); err != nil {
		t.Fatal(err)
	}
	srv := &Server{cfg: config.Config{DataDir: t.TempDir()}, store: st, docker: docker.NewManager(st)}

	var z bytes.Buffer
	zw := zip.NewWriter(&z)
	f, _ := zw.CreateHeader(&zip.FileHeader{Name: "big.bin", Method: zip.Store})
	_, _ = f.Write(bytes.Repeat([]byte("x"), 8<<10))
	_ = zw.Close()

	r := httptest.NewRequest("POST", "/api/containers/abc/files/extract?path=/tmp&name=a.zip", bytes.NewReader(z.Bytes()))
	r = withURLParam(r, "id", "abc")
	w := httptest.NewRecorder()
	srv.handleExtractFile(w, r)
	if w.Code != 413 {
		t.Fatalf("status = %d, want 413: %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "larger than the 1 KiB limit") {
		t.Errorf("the error should name the limit: %s", w.Body.String())
	}
}

// The tar and tar.gz branches stream the body straight into the daemon's copy,
// so the request body limit trips inside that call: it must still be a 413,
// not a dial/copy error inside a 200. A fake daemon that reads the whole body
// stands in for Docker.
func TestExtractTarOverTheArchiveLimitIs413(t *testing.T) {
	old := docker.MaxArchiveUploadBytes
	docker.MaxArchiveUploadBytes = 1 << 10
	t.Cleanup(func() { docker.MaxArchiveUploadBytes = old })

	daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Api-Version", "1.47")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte("{}"))
	}))
	t.Cleanup(daemon.Close)

	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	hostID, err := st.CreateHost(context.Background(), &store.Host{Name: "fake", Kind: "tcp", Address: "tcp://" + daemon.Listener.Addr().String()})
	if err != nil {
		t.Fatal(err)
	}
	mgr := docker.NewManager(st)
	t.Cleanup(mgr.Close)
	srv := &Server{cfg: config.Config{DataDir: t.TempDir()}, store: st, docker: mgr}

	noise := make([]byte, 8<<10) // incompressible, so the gzip is over the limit too
	if _, err := rand.Read(noise); err != nil {
		t.Fatal(err)
	}
	var tb bytes.Buffer
	tw := tar.NewWriter(&tb)
	_ = tw.WriteHeader(&tar.Header{Name: "big.bin", Mode: 0o644, Size: int64(len(noise))})
	_, _ = tw.Write(noise)
	_ = tw.Close()
	var gzb bytes.Buffer
	gw := gzip.NewWriter(&gzb)
	_, _ = gw.Write(tb.Bytes())
	_ = gw.Close()

	for name, body := range map[string][]byte{"a.tar": tb.Bytes(), "a.tgz": gzb.Bytes(), "a.tar.gz": gzb.Bytes()} {
		t.Run(name, func(t *testing.T) {
			r := httptest.NewRequest("POST", fmt.Sprintf("/api/containers/abc/files/extract?host=%d&path=/tmp&name=%s", hostID, name), bytes.NewReader(body))
			r = withURLParam(r, "id", "abc")
			w := httptest.NewRecorder()
			srv.handleExtractFile(w, r)
			if w.Code != 413 {
				t.Fatalf("status = %d, want 413: %s", w.Code, w.Body.String())
			}
			if !strings.Contains(w.Body.String(), "larger than the 1 KiB limit") {
				t.Errorf("the error should name the limit: %s", w.Body.String())
			}
		})
	}
}

// A zip with too many entries is refused like an oversized one: a 413 that
// says why, not an error inside a 200.
func TestExtractZipWithTooManyEntriesIs413(t *testing.T) {
	old := docker.MaxZipEntries
	docker.MaxZipEntries = 10
	t.Cleanup(func() { docker.MaxZipEntries = old })

	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	if err := st.EnsureLocalHost(context.Background()); err != nil {
		t.Fatal(err)
	}
	srv := &Server{cfg: config.Config{DataDir: t.TempDir()}, store: st, docker: docker.NewManager(st)}

	var z bytes.Buffer
	zw := zip.NewWriter(&z)
	for i := range 11 {
		_, _ = zw.CreateHeader(&zip.FileHeader{Name: fmt.Sprintf("e%d", i), Method: zip.Store})
	}
	_ = zw.Close()

	r := httptest.NewRequest("POST", "/api/containers/abc/files/extract?path=/tmp&name=a.zip", bytes.NewReader(z.Bytes()))
	r = withURLParam(r, "id", "abc")
	w := httptest.NewRecorder()
	srv.handleExtractFile(w, r)
	if w.Code != 413 {
		t.Fatalf("status = %d, want 413: %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "too many entries") {
		t.Errorf("the error should say why: %s", w.Body.String())
	}
}

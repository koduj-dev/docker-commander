package api

import (
	"archive/zip"
	"bytes"
	"context"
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

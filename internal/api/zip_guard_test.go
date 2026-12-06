package api

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/koduj-dev/docker-commander/internal/config"
	"github.com/koduj-dev/docker-commander/internal/docker"
	"github.com/koduj-dev/docker-commander/internal/store"
)

// Every uploaded zip goes through docker.CheckZip before zip.NewReader
// allocates a record per directory entry. The limit is lowered to 10 here
// and each archive carries 11 empty entries.
func lowerZipEntryLimit(t *testing.T) {
	t.Helper()
	old := docker.MaxZipEntries
	docker.MaxZipEntries = 10
	t.Cleanup(func() { docker.MaxZipEntries = old })
}

func elevenEntryZip(t *testing.T) []byte {
	t.Helper()
	var b bytes.Buffer
	zw := zip.NewWriter(&b)
	for i := range 11 {
		if _, err := zw.CreateHeader(&zip.FileHeader{Name: fmt.Sprintf("e%d", i), Method: zip.Store}); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func TestImportProjectRefusesAZipOverTheEntryLimit(t *testing.T) {
	lowerZipEntryLimit(t)
	for _, c := range []struct {
		name string
		body []byte
		code int
		msg  string
	}{
		{"too many entries", elevenEntryZip(t), 413, "too many entries"},
		{"not a zip", []byte("definitely not a zip archive"), 400, "not a valid .zip archive"},
	} {
		t.Run(c.name, func(t *testing.T) {
			// A real store, fresh per case: without the guard the import goes
			// on and must fail an assertion here, not panic.
			srv := newAlertServer(t)
			r := httptest.NewRequest("POST", "/api/projects/import?name=x", bytes.NewReader(c.body))
			w := httptest.NewRecorder()
			srv.handleImportProject(w, r)
			if w.Code != c.code || !strings.Contains(w.Body.String(), c.msg) {
				t.Errorf("status %d %s, want %d with %q", w.Code, w.Body.String(), c.code, c.msg)
			}
			if ps, err := srv.store.ListProjects(r.Context()); err != nil || len(ps) != 0 {
				t.Errorf("a refused import left %d project(s) behind (err %v)", len(ps), err)
			}
		})
	}
}

func TestRecoveryBundleRefusesAZipOverTheEntryLimit(t *testing.T) {
	lowerZipEntryLimit(t)
	_, _, err := parseRecoveryBundle(wrapPlainBundle(t, elevenEntryZip(t)), "")
	if err == nil || !strings.Contains(err.Error(), "too many entries") {
		t.Fatalf("want the bundle refused for its entry count, got %v", err)
	}
}

func TestRevisionSnapshotRefusesAZipOverTheEntryLimit(t *testing.T) {
	lowerZipEntryLimit(t)
	srv := &Server{cfg: config.Config{DataDir: t.TempDir()}}
	p := &store.Project{ID: 1}
	path := srv.revisionZipPath(p.ID, 1)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, elevenEntryZip(t), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := srv.loadRevisionZip(p, 1)
	if !errors.Is(err, docker.ErrArchiveTooManyEntries) || !strings.Contains(err.Error(), "over the limit") {
		t.Fatalf("want the snapshot refused with a clear reason, got %v", err)
	}
}

// A deploy whose project folder is over the zip limits records the revision
// as not restorable, with the reason, and keeps no snapshot that a later diff
// or restore would refuse anyway.
func TestRevisionCaptureOverTheEntryLimitIsNotRestorable(t *testing.T) {
	lowerZipEntryLimit(t)
	srv, id := newProjectServer(t)
	ctx := context.Background()
	p, err := srv.store.ProjectByID(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	for i := range 11 {
		if err := os.WriteFile(filepath.Join(srv.projectRoot(id), fmt.Sprintf("f%d", i)), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	srv.captureRevision(ctx, p, nil, "out", "test", "tester")
	revs, err := srv.store.ListRevisions(ctx, id)
	if err != nil || len(revs) != 1 {
		t.Fatalf("the deploy must still be recorded: %v %+v", err, revs)
	}
	if revs[0].Valid || !strings.Contains(revs[0].ValidationError, "can't be restored") || !strings.Contains(revs[0].ValidationError, "too many entries") {
		t.Fatalf("want the revision marked not restorable with the reason, got valid=%v %q", revs[0].Valid, revs[0].ValidationError)
	}
	if _, err := os.Stat(srv.revisionZipPath(id, revs[0].Revision)); !os.IsNotExist(err) {
		t.Errorf("no snapshot should be kept for it: %v", err)
	}

	// Under the limit, the same capture keeps a restorable snapshot.
	docker.MaxZipEntries = 100
	srv.captureRevision(ctx, p, nil, "out", "test", "tester")
	revs, _ = srv.store.ListRevisions(ctx, id)
	var newest store.ProjectRevision
	for _, r := range revs {
		if r.Revision > newest.Revision {
			newest = r
		}
	}
	if !newest.Valid {
		t.Fatalf("under the limit the revision must be restorable: %q", newest.ValidationError)
	}
	if _, err := srv.loadRevisionZip(p, newest.Revision); err != nil {
		t.Fatalf("its snapshot must open: %v", err)
	}
}

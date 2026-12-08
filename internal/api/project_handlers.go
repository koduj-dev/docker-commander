package api

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"
	"golang.org/x/text/unicode/norm"

	"github.com/koduj-dev/docker-commander/internal/auth"
	"github.com/koduj-dev/docker-commander/internal/docker"
	"github.com/koduj-dev/docker-commander/internal/store"
)

// Compose Projects are managed folders (compose file + sidecar config/script
// files) deployed via the `docker compose` CLI on the host running Docker
// Commander. They are LOCAL-ONLY: the CLI follows its own Docker context, which
// is independent of the per-host SDK selector, so these routes ignore `?host=`.

const (
	maxProjectFiles     = 100
	maxProjectFileBytes = 1 << 20  // 1 MiB per file
	maxImportBytes      = 32 << 20 // 32 MiB for an imported .zip

	// Seeded/edited project files get bind-mounted into containers that commonly
	// run as a non-root uid that doesn't match the writer (nginx → uid 101,
	// php-fpm → www-data), so the files must be world-readable and their dirs
	// world-traversable or the container gets EACCES. Confinement comes from the
	// data dir itself (0700, owned by the service user — see config.DataDir), not
	// from these per-file bits; the project root dir stays 0700. (These assume a
	// standard umask — the shipped systemd unit doesn't set a restrictive UMask;
	// a hardened UMask=0077 would strip the world bits and re-break bind mounts.)
	projectFileMode = 0o644
	projectDirMode  = 0o755
)

// starterCompose seeds a new project so the editor isn't empty. The top-level
// name matches the slug (the -p flag we deploy with still wins, but it reads
// nicely and documents the project name).
func starterCompose(slug string) string {
	return "name: " + slug + `

services:
  app:
    image: nginx:alpine
    ports:
      - "8080:80"
`
}

type projectJSON struct {
	ID          int64  `json:"id"`
	Name        string `json:"name"`
	Slug        string `json:"slug"`
	ComposeFile string `json:"composeFile"`
	HostID      int64  `json:"hostId"`
	// AllowRemoteHostPaths surfaces the opt-in so Settings can show it and the
	// deploy path can explain why external binds were allowed through.
	AllowRemoteHostPaths bool   `json:"allowRemoteHostPaths"`
	HostName             string `json:"hostName,omitempty"` // resolved label; "" = local
	// LastDeployedProfiles is what's ACTUALLY running (the profiles used on the
	// last successful deploy), distinct from whatever the UI has selected for
	// the next deploy (a client-only preference — see Projects.tsx). Always an
	// array (never omitted) so the frontend can tell "never deployed"/"deployed
	// with no profiles" (empty array) apart from a field that's simply missing.
	LastDeployedProfiles []string `json:"lastDeployedProfiles"`
	CreatedBy            string   `json:"createdBy"`
	CreatedAt            string   `json:"createdAt"`
	UpdatedAt            string   `json:"updatedAt"`
}

func toProjectJSON(p store.Project, hostName string) projectJSON {
	profiles := p.LastDeployedProfiles
	if profiles == nil {
		profiles = []string{}
	}
	return projectJSON{
		ID: p.ID, Name: p.Name, Slug: p.Slug, ComposeFile: p.ComposeFile,
		HostID: p.HostID, HostName: hostName,
		AllowRemoteHostPaths: p.AllowRemoteHostPaths,
		LastDeployedProfiles: profiles,
		CreatedBy:            p.CreatedBy,
		CreatedAt:            p.CreatedAt.Format("2006-01-02T15:04:05Z07:00"),
		UpdatedAt:            p.UpdatedAt.Format("2006-01-02T15:04:05Z07:00"),
	}
}

// hostNames returns an id→name map for resolving a project's target host label.
func (s *Server) hostNames(ctx context.Context) map[int64]string {
	hosts, err := s.store.ListHosts(ctx)
	if err != nil {
		return nil
	}
	m := make(map[int64]string, len(hosts))
	for _, h := range hosts {
		m[h.ID] = h.Name
	}
	return m
}

type projectFileJSON struct {
	Name     string `json:"name"`
	Size     int64  `json:"size"`
	Content  string `json:"content"`
	IsDir    bool   `json:"isDir,omitempty"`
	TooLarge bool   `json:"tooLarge,omitempty"`
	Binary   bool   `json:"binary,omitempty"`
}

// looksBinary reports whether data is non-text (invalid UTF-8 or contains a NUL
// byte) — such files are surfaced as download-only instead of editable text.
func looksBinary(data []byte) bool {
	return !utf8.Valid(data) || bytes.IndexByte(data, 0) >= 0
}

// projectRoot derives a project's folder from its ID (never stored, so renames
// never move files).
func (s *Server) projectRoot(id int64) string {
	return filepath.Join(s.cfg.DataDir, "projects", strconv.FormatInt(id, 10))
}

func projectID(r *http.Request) (int64, error) {
	return strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
}

// handleListProjects returns the managed projects plus whether the compose CLI
// is available (the page disables Deploy/Down when it isn't).
func (s *Server) handleListProjects(w http.ResponseWriter, r *http.Request) {
	projects, err := s.store.ListProjects(r.Context())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	names := s.hostNames(r.Context())
	// A project names its target host, so listing one on an out-of-scope host
	// would disclose that host's workloads to someone who can't deploy there.
	// Scoped by the "projects" grant, not reach in other sections.
	visible := s.sectionVisibleHosts(r, "projects")
	out := make([]projectJSON, 0, len(projects))
	for _, p := range projects {
		if !visible(p.HostID) {
			continue
		}
		out = append(out, toProjectJSON(p, names[p.HostID]))
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"projects":         out,
		"composeAvailable": docker.ComposeAvailable(r.Context()),
	})
}

// handleCreateProject creates a project folder seeded from a template, a builder
// block selection, or (by default) a starter compose file. The slug is derived
// from the name (compose-legal); a collision is 409.
func (s *Server) handleCreateProject(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name      string            `json:"name"`
		HostID    int64             `json:"hostId"` // target host; 0 = local
		Template  *templateRef      `json:"template"`
		Instances []blockInstance   `json:"instances"`
		Blocks    []templateRef     `json:"blocks"` // legacy: each becomes a keyless instance
		Fragments []templateRef     `json:"fragments"`
		Variables map[string]string `json:"variables"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid body")
		return
	}
	name := strings.TrimSpace(body.Name)
	if name == "" {
		writeErr(w, http.StatusBadRequest, "name is required")
		return
	}
	if err := s.validateHostID(r.Context(), body.HostID); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := s.requireHostAccess(r, body.HostID); err != nil {
		writeErr(w, http.StatusForbidden, err.Error())
		return
	}
	slug := slugify(name)

	instances := body.Instances
	for _, b := range body.Blocks {
		instances = append(instances, blockInstance{Block: b})
	}
	// Resolve the scaffold before creating anything, so a bad template/block
	// reference fails cleanly without leaving a half-created project behind.
	files, err := s.resolveSeedFiles(r.Context(), slug, name, body.Template, instances, body.Fragments, body.Variables)
	if errors.Is(err, store.ErrNotFound) {
		writeErr(w, http.StatusNotFound, "template or block not found")
		return
	}
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}

	id, err := s.store.CreateProject(r.Context(), &store.Project{
		Name: name, Slug: slug, ComposeFile: "compose.yml", HostID: body.HostID,
		CreatedBy: currentUsername(r),
	})
	if errors.Is(err, store.ErrDuplicate) {
		writeErr(w, http.StatusConflict, "a project with the name \""+slug+"\" already exists")
		return
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}

	root := s.projectRoot(id)
	if err := os.MkdirAll(root, 0o700); err != nil {
		_ = s.store.DeleteProject(r.Context(), id)
		writeErr(w, http.StatusInternalServerError, "could not create project folder: "+err.Error())
		return
	}
	// Seed the resolved files; roll back the row + folder on any write error so we
	// never return 200 over a half-created project.
	if err := seedProjectFiles(root, files); err != nil {
		_ = os.RemoveAll(root)
		_ = s.store.DeleteProject(r.Context(), id)
		writeErr(w, http.StatusInternalServerError, "could not seed project: "+err.Error())
		return
	}

	s.auditOn(r, s.daemonHost(r.Context(), body.HostID), "project.create", slug, "")
	writeJSON(w, http.StatusOK, map[string]any{"id": id, "slug": slug})
}

// handleImportProject creates a project from an uploaded .zip (the request body
// is the zip; ?name= sets the display name). Entries are written through the
// same path sandbox as normal file writes.
func (s *Server) handleImportProject(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimSpace(r.URL.Query().Get("name"))
	if name == "" {
		writeErr(w, http.StatusBadRequest, "name is required")
		return
	}
	// 32 MiB of zip. Fitting that inside the server's whole-request timeout would
	// demand a sustained half a megabyte a second, which a modest upstream or a VPN
	// does not have — so this measures silence like the other upload routes.
	data, err := io.ReadAll(io.LimitReader(streamingBody(w, r), maxImportBytes))
	if err != nil {
		writeErr(w, http.StatusBadRequest, "could not read upload")
		return
	}
	// The directory is sized up before zip.NewReader allocates a record per
	// entry: 32 MiB holds ~700,000 empty ones.
	if err := docker.CheckZip(bytes.NewReader(data), int64(len(data))); err != nil {
		if errors.Is(err, docker.ErrArchiveTooManyEntries) {
			writeErr(w, http.StatusRequestEntityTooLarge, err.Error())
			return
		}
		writeErr(w, http.StatusBadRequest, "not a valid .zip archive")
		return
	}
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		writeErr(w, http.StatusBadRequest, "not a valid .zip archive")
		return
	}

	slug := slugify(name)
	id, err := s.store.CreateProject(r.Context(), &store.Project{Name: name, Slug: slug, CreatedBy: currentUsername(r)})
	if errors.Is(err, store.ErrDuplicate) {
		writeErr(w, http.StatusConflict, "a project with the name \""+slug+"\" already exists")
		return
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	root := s.projectRoot(id)
	if err := os.MkdirAll(root, 0o700); err != nil {
		_ = s.store.DeleteProject(r.Context(), id)
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}

	count := extractZipToDir(zr, root)

	s.auditOn(r, s.daemonHost(r.Context(), 0), "project.import", slug, "") // imports land on the local daemon
	writeJSON(w, http.StatusOK, map[string]any{"id": id, "slug": slug, "files": count})
}

// extractZipToDir writes every file in zr under root, rejecting path
// traversal/absolute entries (safeJoin), oversized files and anything past
// maxProjectFiles. Shared by project import and revision restore — both are
// "make this directory look like this zip", just with the zip coming from a
// different place. Returns how many files were actually written; a per-file
// failure (a bad path, a read error) is skipped rather than aborting the
// whole extraction.
func extractZipToDir(zr *zip.Reader, root string) int {
	if os.MkdirAll(root, projectDirMode) != nil {
		return 0
	}
	rt, err := os.OpenRoot(root)
	if err != nil {
		return 0
	}
	defer rt.Close()
	count := 0
	for _, f := range zr.File {
		if f.FileInfo().IsDir() || count >= maxProjectFiles {
			continue
		}
		full, err := safeJoin(root, f.Name) // rejects traversal/absolute
		if err != nil || f.UncompressedSize64 > maxProjectFileBytes {
			continue
		}
		rc, err := f.Open()
		if err != nil {
			continue
		}
		content, _ := io.ReadAll(io.LimitReader(rc, maxProjectFileBytes))
		rc.Close()
		rel, err := rootRel(root, full)
		if err != nil {
			continue
		}
		if writeRootFile(rt, rel, content, projectDirMode, projectFileMode) == nil {
			count++
		}
	}
	return count
}

// handleGetProject returns a single project's metadata.
func (s *Server) handleGetProject(w http.ResponseWriter, r *http.Request) {
	p, ok := s.loadProject(w, r)
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, toProjectJSON(*p, s.hostNames(r.Context())[p.HostID]))
}

// handleDeleteProject removes a project. Refuses if it's currently deployed,
// unless ?force=1, in which case it runs `docker compose down` first.
func (s *Server) handleDeleteProject(w http.ResponseWriter, r *http.Request) {
	p, ok := s.loadProject(w, r)
	if !ok {
		return
	}
	release, ok := projectOpOrConflict(w, p.ID, "deleting the project")
	if !ok {
		return
	}
	defer release()
	force := r.URL.Query().Get("force") == "1"

	if s.projectDeployed(r, p.Slug, p.HostID) {
		if !force {
			writeErr(w, http.StatusConflict, "project is deployed — bring it down first (or force)")
			return
		}
		if err := s.requireHostAccess(r, p.HostID); err != nil {
			writeErr(w, http.StatusForbidden, err.Error())
			return
		}
		env, cleanup, err := s.projectComposeEnv(r.Context(), p, s.projectRoot(p.ID))
		if err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		out, derr := docker.ComposeDown(r.Context(), s.projectRoot(p.ID), p.Slug, env)
		cleanup()
		if derr != nil {
			writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": "compose down failed: " + derr.Error(), "output": out})
			return
		}
		s.auditProject(r, p, "project.down", "force-delete")
	}

	// Seeded volumes on the target host are the project's data, so they are only
	// removed when the caller explicitly asked (?volumes=1). Done before the row
	// goes away, since the host id lives on it. A failure here doesn't abort the
	// delete — the project is still going — it's reported instead.
	var removedVolumes []string
	var volumeErr string
	if r.URL.Query().Get("volumes") == "1" && p.HostID != 0 {
		if err := s.requireHostAccess(r, p.HostID); err != nil {
			writeErr(w, http.StatusForbidden, err.Error())
			return
		}
		var rerr error
		removedVolumes, rerr = s.docker.RemoveSeedVolumes(r.Context(), p.HostID, p.Slug)
		if rerr != nil {
			volumeErr = rerr.Error()
		}
		if len(removedVolumes) > 0 {
			s.auditProject(r, p, "project.seed_volumes.remove", strings.Join(removedVolumes, ","))
		}
	}

	if err := os.RemoveAll(s.projectRoot(p.ID)); err != nil {
		writeErr(w, http.StatusInternalServerError, "could not remove files: "+err.Error())
		return
	}
	// Revision snapshots (project_revisions.go's zipDir of the whole project
	// directory, so potentially carrying .env/secrets just like the project
	// root above) live in a SEPARATE directory that store.DeleteProject's own
	// doc comment explicitly leaves to the caller — it only removes the DB
	// rows. Skipping this leaves those files orphaned on disk forever, with
	// no reachable DB record and outside what a routine backup captures.
	if err := os.RemoveAll(s.projectRevisionsDir(p.ID)); err != nil {
		writeErr(w, http.StatusInternalServerError, "could not remove revision snapshots: "+err.Error())
		return
	}
	if err := s.store.DeleteProject(r.Context(), p.ID); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.auditProject(r, p, "project.delete", "")
	resp := map[string]any{"ok": true, "removedVolumes": removedVolumes}
	if volumeErr != "" {
		resp["volumeError"] = volumeErr
	}
	writeJSON(w, http.StatusOK, resp)
}

// handleProjectSeedVolumes lists the volumes seeded for a project on its target
// host, so the delete flow can say how many there are before offering to remove
// them (they hold data, so the user has to opt in knowingly).
func (s *Server) handleProjectSeedVolumes(w http.ResponseWriter, r *http.Request) {
	p, ok := s.loadProject(w, r)
	if !ok {
		return
	}
	if p.HostID == 0 {
		// Seeding only happens for remote deploys, so a local project has none.
		writeJSON(w, http.StatusOK, map[string]any{"volumes": []string{}})
		return
	}
	if err := s.requireHostAccess(r, p.HostID); err != nil {
		writeErr(w, http.StatusForbidden, err.Error())
		return
	}
	names, err := s.docker.ListSeedVolumes(r.Context(), p.HostID, p.Slug)
	if err != nil {
		// The host may be unreachable; that shouldn't block deleting a project.
		writeJSON(w, http.StatusOK, map[string]any{"volumes": []string{}, "error": err.Error()})
		return
	}
	if names == nil {
		names = []string{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"volumes": names})
}

// handleListProjectFiles returns every file in the project folder with content
// (projects are small and bounded by maxProjectFiles/maxProjectFileBytes).
func (s *Server) handleListProjectFiles(w http.ResponseWriter, r *http.Request) {
	p, ok := s.loadProject(w, r)
	if !ok {
		return
	}
	out, err := listFilesInRoot(s.projectRoot(p.ID))
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// listFilesInRoot walks a project/template folder and returns every file with
// its content (binary/oversized files are flagged, not inlined). Shared by the
// project and template file listings — both fold to the same caps and sandboxing.
func listFilesInRoot(root string) ([]projectFileJSON, error) {
	var out []projectFileJSON
	err := walkRoot(root, func(fsys fs.FS, name string, d fs.DirEntry, err error) error {
		if err != nil || name == "." || d.Type()&fs.ModeSymlink != 0 {
			return err
		}
		if d.IsDir() {
			out = append(out, projectFileJSON{Name: name, IsDir: true})
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if info.Size() > maxProjectFileBytes {
			out = append(out, projectFileJSON{Name: name, Size: info.Size(), TooLarge: true})
			return nil
		}
		data, err := fs.ReadFile(fsys, name)
		if err != nil {
			return err
		}
		if looksBinary(data) {
			// Binary/data files (datasets, images, archives) live alongside the
			// compose file but can't be edited as text — surface them as
			// download-only with no content payload.
			out = append(out, projectFileJSON{Name: name, Size: info.Size(), Binary: true})
			return nil
		}
		out = append(out, projectFileJSON{Name: name, Size: info.Size(), Content: string(data)})
		return nil
	})
	if err != nil {
		return nil, err
	}
	if out == nil {
		out = []projectFileJSON{}
	}
	return out, nil
}

// handleWriteProjectFile creates or overwrites one file in the project folder.
func (s *Server) handleWriteProjectFile(w http.ResponseWriter, r *http.Request) {
	p, ok := s.loadProject(w, r)
	if !ok {
		return
	}
	release, ok := projectOpOrConflict(w, p.ID, "a file save")
	if !ok {
		return
	}
	defer release()
	var body struct {
		Name    string `json:"name"`
		Content string `json:"content"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid body")
		return
	}
	if len(body.Content) > maxProjectFileBytes {
		writeErr(w, http.StatusRequestEntityTooLarge, "file too large")
		return
	}
	root := s.projectRoot(p.ID)
	full, err := safeJoin(root, body.Name)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	// Enforce a file-count cap when adding a new file.
	if missingInRoot(root, full) {
		if n, _ := countFiles(root); n >= maxProjectFiles {
			writeErr(w, http.StatusBadRequest, "too many files in this project")
			return
		}
	}
	if err := writeInRoot(root, full, []byte(body.Content), projectDirMode, projectFileMode); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	_ = s.store.TouchProject(r.Context(), p.ID)
	s.auditProject(r, p, "project.file.write", body.Name)
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// handleUploadProjectFileRaw stores a raw (possibly binary) file in the project
// folder from an octet-stream body — ?path=<name>. Lets datasets/binaries live
// alongside the compose file without passing through the JSON text editor.
func (s *Server) handleUploadProjectFileRaw(w http.ResponseWriter, r *http.Request) {
	p, ok := s.loadProject(w, r)
	if !ok {
		return
	}
	release, ok := projectOpOrConflict(w, p.ID, "an upload")
	if !ok {
		return
	}
	defer release()
	root := s.projectRoot(p.ID)
	name := r.URL.Query().Get("path")
	full, err := safeJoin(root, name)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	// Enforce the file-count cap when adding a new file.
	if missingInRoot(root, full) {
		if n, _ := countFiles(root); n >= maxProjectFiles {
			writeErr(w, http.StatusBadRequest, "too many files in this project")
			return
		}
	}
	data, err := io.ReadAll(io.LimitReader(r.Body, maxProjectFileBytes+1))
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if len(data) > maxProjectFileBytes {
		writeErr(w, http.StatusRequestEntityTooLarge, "file too large")
		return
	}
	if err := writeInRoot(root, full, data, projectDirMode, projectFileMode); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	_ = s.store.TouchProject(r.Context(), p.ID)
	s.auditProject(r, p, "project.file.upload", name)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "bytes": len(data)})
}

// handleDownloadProjectFile streams one file from the project folder (?path=)
// as an attachment — works for both text and binary files.
func (s *Server) handleDownloadProjectFile(w http.ResponseWriter, r *http.Request) {
	p, ok := s.loadProject(w, r)
	if !ok {
		return
	}
	name := r.URL.Query().Get("path")
	root := s.projectRoot(p.ID)
	full, err := safeJoin(root, name)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	f, err := openInRoot(root, full)
	if err != nil {
		writeErr(w, http.StatusNotFound, "file not found")
		return
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || info.IsDir() {
		writeErr(w, http.StatusBadRequest, "not a file")
		return
	}
	s.auditProject(r, p, "project.file.download", name)
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", "attachment; filename=\""+headerFilename(filepath.Base(full))+"\"")
	http.ServeContent(w, r, info.Name(), info.ModTime(), f)
}

// headerFilename replaces characters that aren't safe in a Content-Disposition
// value (control chars, quotes, backslashes). Project filenames are
// user-controlled and net/http panics when written into an invalid header.
func headerFilename(name string) string {
	return strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f || r == '"' || r == '\\' {
			return '_'
		}
		return r
	}, name)
}

// handleDeleteProjectFile removes one file (?path=).
func (s *Server) handleDeleteProjectFile(w http.ResponseWriter, r *http.Request) {
	p, ok := s.loadProject(w, r)
	if !ok {
		return
	}
	release, ok := projectOpOrConflict(w, p.ID, "a file delete")
	if !ok {
		return
	}
	defer release()
	root := s.projectRoot(p.ID)
	full, err := safeJoin(root, r.URL.Query().Get("path"))
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := removeInRoot(root, full); err != nil && !errors.Is(err, os.ErrNotExist) {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	_ = s.store.TouchProject(r.Context(), p.ID)
	s.auditProject(r, p, "project.file.delete", r.URL.Query().Get("path"))
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// handleMakeProjectDir creates an (empty) folder in the project.
func (s *Server) handleMakeProjectDir(w http.ResponseWriter, r *http.Request) {
	p, ok := s.loadProject(w, r)
	if !ok {
		return
	}
	release, ok := projectOpOrConflict(w, p.ID, "a new folder")
	if !ok {
		return
	}
	defer release()
	var body struct {
		Name string `json:"name"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid body")
		return
	}
	root := s.projectRoot(p.ID)
	full, err := safeJoin(root, body.Name)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := mkdirInRoot(root, full, projectDirMode); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.auditProject(r, p, "project.dir.create", body.Name)
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// handleRenameProject changes the display name. The slug (compose project name)
// is immutable, so deployments stay stable.
func (s *Server) handleRenameProject(w http.ResponseWriter, r *http.Request) {
	p, ok := s.loadProject(w, r)
	if !ok {
		return
	}
	release, ok := projectOpOrConflict(w, p.ID, "a settings change")
	if !ok {
		return
	}
	defer release()
	var body struct {
		Name                 string `json:"name"`
		HostID               int64  `json:"hostId"`
		AllowRemoteHostPaths bool   `json:"allowRemoteHostPaths"`
		// TearDownOldHost brings the stack down on the host being moved AWAY from.
		// Opt-in and destructive, so the UI asks first; declining leaves the old
		// copy running, which is the behaviour that shipped before this existed.
		TearDownOldHost bool `json:"tearDownOldHost"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid body")
		return
	}
	name := strings.TrimSpace(body.Name)
	if name == "" {
		writeErr(w, http.StatusBadRequest, "name is required")
		return
	}
	if err := s.validateHostID(r.Context(), body.HostID); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := s.requireHostAccess(r, body.HostID); err != nil {
		writeErr(w, http.StatusForbidden, err.Error())
		return
	}
	// Turning the opt-in ON means "mount arbitrary paths on the remote host", so
	// it needs the same authority as managing hosts — not merely project access.
	// Turning it OFF only ever narrows, so it stays allowed.
	//
	// Keeping it ON while moving the project is the same grant on a NEW host: the
	// admin who allowed host paths allowed them on the old one. Without this the
	// opt-in travelled with the project to any host the caller could merely read
	// (GHSA-j64h-39pj-r6jx).
	//
	// Compared as normalized ids: 0 and the local row's id are the same host,
	// and saying the same host two ways is not a move.
	moving := s.store.NormalizeHostID(r.Context(), body.HostID) != s.store.NormalizeHostID(r.Context(), p.HostID)
	if body.AllowRemoteHostPaths && (!p.AllowRemoteHostPaths || moving) {
		if err := s.requireHostsPermission(r, body.HostID); err != nil {
			writeErr(w, http.StatusForbidden, err.Error())
			return
		}
	}
	// Retargeting a DEPLOYED project leaves the old host running the stack: the
	// app has no record that it should be torn down, so the operator ends up with
	// two live copies and only one of them visible as "the project's host". When
	// asked, bring the old one down first — before the row moves, because the
	// teardown needs the OLD host id and a failure must not strand the stack
	// somewhere the app no longer points at.
	var teardown *teardownResult
	if body.TearDownOldHost && body.HostID != p.HostID {
		// The OLD host needs the caller's authority just as much as the new one:
		// otherwise "move it away" becomes a way to stop workloads on a host you
		// were scoped away from. Checked here, separately from the teardown, so a
		// refusal is a 403 and not swallowed into the 502 below — the two mean
		// very different things to whoever is reading the error.
		if err := s.requireHostAccess(r, p.HostID); err != nil {
			writeErr(w, http.StatusForbidden, err.Error())
			return
		}
		res, err := s.tearDownOnHost(r, p, p.HostID)
		if err != nil {
			writeErr(w, http.StatusBadGateway,
				"could not bring the project down on its current host, so it was NOT moved: "+err.Error())
			return
		}
		teardown = res
	}
	if err := s.store.UpdateProjectSettings(r.Context(), p.ID, name, body.HostID, body.AllowRemoteHostPaths); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	// Logged under the host the project lives on from now on. Bringing it down
	// on the old host is its own entry (project.down), under the old host.
	moved := *p
	moved.HostID = body.HostID
	s.auditProject(r, &moved, "project.rename", name)
	if body.HostID != p.HostID {
		detail := "host " + strconv.FormatInt(p.HostID, 10) + " → " + strconv.FormatInt(body.HostID, 10)
		if teardown != nil {
			detail += " (old host torn down)"
		} else {
			detail += " (old host left running)"
		}
		s.auditProject(r, &moved, "project.retarget", detail)
	}
	if body.AllowRemoteHostPaths != p.AllowRemoteHostPaths {
		// Audited separately: this one changes what the project may mount.
		s.auditProject(r, &moved, "project.remote_host_paths", boolWord(body.AllowRemoteHostPaths))
	}
	out := map[string]any{"ok": true}
	if teardown != nil {
		out["tornDown"] = true
		out["output"] = teardown.output
		out["removedVolumes"] = teardown.removedVolumes
		if teardown.volumeErr != "" {
			out["volumeError"] = teardown.volumeErr
		}
	}
	writeJSON(w, http.StatusOK, out)
}

// teardownResult reports what bringing a project down on a host actually did.
type teardownResult struct {
	output         string
	removedVolumes []string
	volumeErr      string
}

// tearDownOnHost runs `docker compose down` for a project against a SPECIFIC
// host — the one it is currently on, which is not necessarily p.HostID by the
// time the caller is finished. The project value is copied with hostID applied so
// the compose environment resolves to that daemon.
//
// Seeded volumes go too: they are per-host copies of the project's bind sources,
// so leaving them behind on a host the project no longer targets is litter that
// nothing will ever clean up. Their removal is best-effort and reported rather
// than fatal — the stack being down is the part that matters.
func (s *Server) tearDownOnHost(r *http.Request, p *store.Project, hostID int64) (*teardownResult, error) {
	if !docker.ComposeAvailable(r.Context()) {
		return nil, errors.New("the `docker compose` CLI is not available on the host running Docker Commander")
	}
	if err := s.requireHostAccess(r, hostID); err != nil {
		return nil, err
	}
	onHost := *p
	onHost.HostID = hostID

	dir := s.projectRoot(p.ID)
	env, cleanup, err := s.projectComposeEnv(r.Context(), &onHost, dir)
	if err != nil {
		return nil, err
	}
	defer cleanup()
	out, err := docker.ComposeDown(r.Context(), dir, p.Slug, env)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", strings.TrimSpace(out), err)
	}
	s.auditOn(r, s.daemonHost(r.Context(), hostID), "project.down", p.Slug, "retarget from host "+strconv.FormatInt(hostID, 10))

	res := &teardownResult{output: out}
	if hostID != 0 {
		removed, rerr := s.docker.RemoveSeedVolumes(r.Context(), hostID, p.Slug)
		res.removedVolumes = removed
		if rerr != nil {
			res.volumeErr = rerr.Error()
		}
		if len(removed) > 0 {
			s.auditProject(r, p, "project.seed_volumes.remove", strings.Join(removed, ","))
		}
	}
	return res, nil
}

// handleDeployProject runs `docker compose up -d` (with any selected profiles).
func (s *Server) handleDeployProject(w http.ResponseWriter, r *http.Request) {
	p, ok := s.loadProject(w, r)
	if !ok {
		return
	}
	release, ok := projectOpOrConflict(w, p.ID, "a deploy")
	if !ok {
		return
	}
	defer release()
	if !docker.ComposeAvailable(r.Context()) {
		writeErr(w, http.StatusPreconditionFailed, "the `docker compose` CLI is not available on the host running Docker Commander")
		return
	}
	if err := s.requireHostAccess(r, p.HostID); err != nil {
		writeErr(w, http.StatusForbidden, err.Error())
		return
	}
	var body struct {
		Profiles []string `json:"profiles"`
		// Build is a pointer so "absent" is distinguishable from "false". Absent
		// means REBUILD: a project's whole point is that the files in the editor
		// are what runs, and plain `up -d` reuses an existing image no matter how
		// the Dockerfile or its context changed. Sending false opts out for the
		// rare case where re-sending a large context matters more than freshness.
		Build *bool `json:"build"`
		// Reason is an optional free-text note stored on the resulting revision
		// (see captureRevision) — why this deploy happened, for whoever reads
		// the history later. Blank is fine; a plain deploy usually has no story.
		Reason string `json:"reason"`
		// Pull forces `--pull always` (ComposeUpFilesPull instead of
		// ComposeUpFiles) so a mutable tag whose registry digest moved on is
		// actually re-pulled rather than silently reusing the stale local
		// image — `up`'s own default policy only pulls an image that's
		// missing entirely. Off by default: forcing a registry round trip on
		// every ordinary deploy isn't something to opt production into
		// silently. The Preview screen's "Reconcile now" sends this — it
		// exists specifically to fix the "digest" drift it just reported.
		Pull bool `json:"pull"`
		// ConfirmPolicyWarnings acknowledges any warn-mode policy violation
		// found on THIS deploy (see policyCheckOrRefuse below) — sent by the
		// UI after the operator has seen the violation list and clicked
		// through it. It never affects a block-mode violation, which has no
		// per-deploy override.
		ConfirmPolicyWarnings bool `json:"confirmPolicyWarnings"`
	}
	_ = decodeJSON(r, &body) // body is optional (empty → no profiles, rebuild)
	// Normalized ONCE, here, and reused for the compose command, persistence
	// AND the audit entry below — so all three agree on what was actually
	// selected instead of the compose command silently trimming/deduping its
	// own copy while the stored/audited value kept the raw (and possibly
	// misleading) input.
	body.Profiles = docker.NormalizeProfiles(body.Profiles)
	build := body.Build == nil || *body.Build
	dir := s.projectRoot(p.ID)
	env, files, note, cleanup, seed, err := s.projectDeployEnv(r.Context(), p, dir, body.Profiles)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	defer cleanup()
	if resp, refused := s.policyCheckOrRefuse(r, p, dir, body.Profiles, env, files, body.ConfirmPolicyWarnings, policyKindDeploy); refused {
		writeJSON(w, http.StatusOK, resp)
		return
	}
	// Only after policy has passed does any remote-side write happen — see
	// the seed doc comment on projectDeployEnv.
	if seed != nil {
		if err := seed.Run(r.Context()); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	upFn := docker.ComposeUpFiles
	if body.Pull {
		upFn = docker.ComposeUpFilesPull
	}
	out, err := upFn(r.Context(), dir, p.Slug, body.Profiles, env, files, build)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": err.Error(), "output": out})
		return
	}
	// Persist what was actually deployed with — a failed deploy above returns
	// before this, so "last deployed profiles" never advances past a profile set
	// that isn't actually running. Best-effort like the audit call below: the
	// deploy itself already succeeded, so a write hiccup here shouldn't turn
	// into a user-facing error. But silent isn't the same as invisible — a
	// failure here leaves the UI showing a stale/wrong "Deployed with" badge, so
	// log it (matching how other best-effort store writes, e.g. monitor's
	// InsertAlertEvent, surface a non-fatal error) even though the response
	// still reports success.
	if err := s.store.SetLastDeployedProfiles(r.Context(), p.ID, body.Profiles); err != nil {
		log.Printf("project deploy: persist last deployed profiles for %q: %v", p.Slug, err)
	}
	s.captureRevision(r.Context(), p, body.Profiles, out, body.Reason, currentUsername(r))
	s.auditProject(r, p, "project.deploy", strings.Join(body.Profiles, ","))
	s.autoSilenceForDeploy(r.Context(), p)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "output": out, "note": note})
}

// handleValidateProject runs `docker compose config` over the project to catch
// schema / anchor / interpolation errors before deploying. It returns 200 even
// for an invalid file — the check ran, it just found problems — so the UI can
// show the error message inline.
//
// With an optional {name, content} body it validates the *unsaved* editor
// buffer: the project is copied to a temp dir, the named file overlaid with the
// posted content, and compose config run there. This powers live validation in
// the editor without forcing a save first.
func (s *Server) handleValidateProject(w http.ResponseWriter, r *http.Request) {
	p, ok := s.loadProject(w, r)
	if !ok {
		return
	}
	if !docker.ComposeAvailable(r.Context()) {
		writeJSON(w, http.StatusOK, map[string]any{"valid": false, "unavailable": true,
			"error": "the `docker compose` CLI is not available on the host running Docker Commander"})
		return
	}

	dir := s.projectRoot(p.ID)
	// Optional unsaved-overlay body (decodeJSON tolerates an empty body → the
	// button validates the on-disk files).
	var body struct {
		Name    string `json:"name"`
		Content string `json:"content"`
	}
	if err := decodeJSON(r, &body); err == nil && body.Name != "" {
		tmp, err := s.overlayProject(p.ID, body.Name, body.Content)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		defer os.RemoveAll(tmp)
		dir = tmp
	}

	_, masked, _, serr := s.projectSecretEnvs(r.Context(), p.ID)
	if serr != nil {
		writeErr(w, http.StatusInternalServerError, serr.Error())
		return
	}
	out, err := docker.ComposeConfigEnv(r.Context(), dir, p.Slug, masked)
	if err != nil {
		msg := strings.TrimSpace(out)
		if msg == "" {
			msg = err.Error()
		}
		writeJSON(w, http.StatusOK, map[string]any{"valid": false, "error": msg})
		return
	}
	resp := map[string]any{"valid": true}
	// Surface non-fatal warnings (unset ${VAR}, deprecated keys) even on success.
	if ws := docker.ComposeWarnings(out); len(ws) > 0 {
		resp["warnings"] = ws
	}
	writeJSON(w, http.StatusOK, resp)
}

// handleResolveProject returns the fully-resolved compose config (anchors,
// merge keys, interpolation and extends flattened) — what `up` actually
// deploys. Accepts the same optional {name, content} overlay as validation.
func (s *Server) handleResolveProject(w http.ResponseWriter, r *http.Request) {
	p, ok := s.loadProject(w, r)
	if !ok {
		return
	}
	if !docker.ComposeAvailable(r.Context()) {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false,
			"error": "the `docker compose` CLI is not available on the host running Docker Commander"})
		return
	}
	dir := s.projectRoot(p.ID)
	var body struct {
		Name    string `json:"name"`
		Content string `json:"content"`
	}
	if err := decodeJSON(r, &body); err == nil && body.Name != "" {
		tmp, err := s.overlayProject(p.ID, body.Name, body.Content)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		defer os.RemoveAll(tmp)
		dir = tmp
	}
	_, masked, _, serr := s.projectSecretEnvs(r.Context(), p.ID)
	if serr != nil {
		writeErr(w, http.StatusInternalServerError, serr.Error())
		return
	}
	out, err := docker.ComposeResolvedConfigEnv(r.Context(), dir, p.Slug, masked)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "config": out})
}

// handlePreviewProject reports what deploying this project would change,
// without deploying it: which services would be created/recreated/left
// alone, and — for anything already running — image/digest, env, ports,
// volumes, networks, restart policy, resource limits and healthcheck
// differences (see internal/docker/preview.go and deployfields.go). This is
// the same comparison the `preview_deploy` MCP tool already exposed; the web
// UI gets it as a first-class screen here rather than staying MCP-only.
//
// A GET, not a POST: it changes nothing, so it only needs read access to the
// project, not the write permission loadProject would otherwise require.
func (s *Server) handlePreviewProject(w http.ResponseWriter, r *http.Request) {
	p, ok := s.loadProject(w, r)
	if !ok {
		return
	}
	prev, err := s.mcpPreviewProject(r.Context(), p.ID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, prev)
}

// driftIgnoreBody identifies one (service, kind) drift from a preview's
// ServiceChange — the same pair MarkIgnoredChanges matches on. From/To/Detail
// are the change's own content, echoed back by the client so the server can
// compute the same docker.ChangeFingerprint the preview did — the ignore is
// scoped to that specific fingerprint, not just the (service, kind) pair, so
// a later, different change of the same kind isn't silently also accepted.
type driftIgnoreBody struct {
	Service string `json:"service"`
	Kind    string `json:"kind"`
	From    string `json:"from"`
	To      string `json:"to"`
	Detail  string `json:"detail"`
}

// handleIgnoreDrift records that a specific drift on this project has been
// reviewed and accepted, so future previews stop counting it as active (it
// stays visible, marked "ignored" — see docker.ServiceChange.Ignored).
func (s *Server) handleIgnoreDrift(w http.ResponseWriter, r *http.Request) {
	p, ok := s.loadProject(w, r)
	if !ok {
		return
	}
	var body driftIgnoreBody
	if err := decodeJSON(r, &body); err != nil || body.Service == "" || body.Kind == "" {
		writeErr(w, http.StatusBadRequest, "service and kind are required")
		return
	}
	fp := docker.ChangeFingerprint(docker.ServiceChange{Kind: body.Kind, From: body.From, To: body.To, Detail: body.Detail})
	if err := s.store.IgnoreDrift(r.Context(), p.ID, body.Service, body.Kind, fp); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.auditProject(r, p, "project.drift.ignore", body.Service+":"+body.Kind)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// handleUnignoreDrift reverses handleIgnoreDrift: the next preview counts
// this drift again.
func (s *Server) handleUnignoreDrift(w http.ResponseWriter, r *http.Request) {
	p, ok := s.loadProject(w, r)
	if !ok {
		return
	}
	var body driftIgnoreBody
	if err := decodeJSON(r, &body); err != nil || body.Service == "" || body.Kind == "" {
		writeErr(w, http.StatusBadRequest, "service and kind are required")
		return
	}
	if err := s.store.UnignoreDrift(r.Context(), p.ID, body.Service, body.Kind); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.auditProject(r, p, "project.drift.unignore", body.Service+":"+body.Kind)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// overlayProject copies the project folder to a fresh temp dir and overlays the
// named file with content, returning the temp dir (caller removes it). Used to
// validate unsaved editor buffers against the real (multi-file) project.
func (s *Server) overlayProject(id int64, name, content string) (string, error) {
	root := s.projectRoot(id)
	tmp, err := os.MkdirTemp("", "dc-validate-*")
	if err != nil {
		return "", err
	}
	err = walkRoot(root, func(fsys fs.FS, rel string, d fs.DirEntry, err error) error {
		if err != nil || rel == "." || d.Type()&fs.ModeSymlink != 0 {
			return err
		}
		dst := filepath.Join(tmp, filepath.FromSlash(rel))
		if d.IsDir() {
			return os.MkdirAll(dst, 0o700)
		}
		data, err := fs.ReadFile(fsys, rel)
		if err != nil {
			return err
		}
		return os.WriteFile(dst, data, 0o600)
	})
	if err != nil {
		os.RemoveAll(tmp)
		return "", err
	}
	full, err := safeJoin(tmp, name)
	if err != nil {
		os.RemoveAll(tmp)
		return "", err
	}
	if err := writeInRoot(tmp, full, []byte(content), 0o700, 0o600); err != nil {
		os.RemoveAll(tmp)
		return "", err
	}
	return tmp, nil
}

// handleProjectSummary returns the resolved compose model as JSON so the UI can
// render a services/ports/volumes overview and flag duplicate host ports.
// Accepts the same optional {name, content} overlay as validation.
func (s *Server) handleProjectSummary(w http.ResponseWriter, r *http.Request) {
	p, ok := s.loadProject(w, r)
	if !ok {
		return
	}
	if !docker.ComposeAvailable(r.Context()) {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false,
			"error": "the `docker compose` CLI is not available on the host running Docker Commander"})
		return
	}
	dir := s.projectRoot(p.ID)
	var body struct {
		Name    string `json:"name"`
		Content string `json:"content"`
	}
	if err := decodeJSON(r, &body); err == nil && body.Name != "" {
		tmp, err := s.overlayProject(p.ID, body.Name, body.Content)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		defer os.RemoveAll(tmp)
		dir = tmp
	}
	_, masked, _, serr := s.projectSecretEnvs(r.Context(), p.ID)
	if serr != nil {
		writeErr(w, http.StatusInternalServerError, serr.Error())
		return
	}
	raw, err := docker.ComposeConfigJSONFiles(r.Context(), dir, p.Slug, nil, masked, nil)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "model": json.RawMessage(raw)})
}

// handleCheckDockerfile lints a Dockerfile with `docker build --check` (no build
// steps run). The {content} body is the unsaved editor buffer. Returns 200 even
// when the check finds problems so the UI can show the message.
func (s *Server) handleCheckDockerfile(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.loadProject(w, r); !ok {
		return
	}
	if !docker.BuildCheckAvailable(r.Context()) {
		// Same {level, output} shape as the success/error paths below.
		writeJSON(w, http.StatusOK, map[string]any{"level": "error", "unavailable": true,
			"output": "`docker build --check` (BuildKit/buildx) is not available on the host running Docker Commander"})
		return
	}
	var body struct {
		Content string `json:"content"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid body")
		return
	}
	out, err := docker.DockerfileCheck(r.Context(), body.Content)
	out = strings.TrimSpace(out)
	// Classify by the check output: a parse error is hard ("error"), lint findings
	// are "warning", a clean check is "ok". (Exit code can't tell them apart — both
	// lint warnings and parse errors are non-zero.)
	level := "ok"
	switch {
	case strings.Contains(out, "ERROR:"):
		level = "error"
	case strings.Contains(out, "WARNING:"):
		level = "warning"
	case out == "" && err != nil:
		level = "error"
		out = err.Error()
	}
	writeJSON(w, http.StatusOK, map[string]any{"level": level, "output": out})
}

// handleProjectProfiles lists the compose profiles defined in the project.
func (s *Server) handleProjectProfiles(w http.ResponseWriter, r *http.Request) {
	p, ok := s.loadProject(w, r)
	if !ok {
		return
	}
	if !docker.ComposeAvailable(r.Context()) {
		writeJSON(w, http.StatusOK, map[string]any{"profiles": []string{}})
		return
	}
	_, masked, _, serr := s.projectSecretEnvs(r.Context(), p.ID)
	if serr != nil {
		writeErr(w, http.StatusInternalServerError, serr.Error())
		return
	}
	profiles, err := docker.ComposeProfilesEnv(r.Context(), s.projectRoot(p.ID), p.Slug, masked)
	if err != nil {
		// Best-effort: an invalid compose file just means no profiles to offer.
		writeJSON(w, http.StatusOK, map[string]any{"profiles": []string{}, "error": err.Error()})
		return
	}
	if profiles == nil {
		profiles = []string{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"profiles": profiles})
}

// handleDownProject runs `docker compose down`.
func (s *Server) handleDownProject(w http.ResponseWriter, r *http.Request) {
	s.runProjectCompose(w, r, docker.ComposeDown, "down")
}

// handleRestartProject runs `docker compose restart`.
func (s *Server) handleRestartProject(w http.ResponseWriter, r *http.Request) {
	s.runProjectCompose(w, r, docker.ComposeRestart, "restart")
}

// handleDownloadProject streams the project folder as a zip archive.
func (s *Server) handleDownloadProject(w http.ResponseWriter, r *http.Request) {
	p, ok := s.loadProject(w, r)
	if !ok {
		return
	}
	data, err := zipDir(s.projectRoot(p.ID))
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "could not build project archive: "+err.Error())
		return
	}
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", `attachment; filename="`+p.Slug+`.zip"`)
	_, _ = w.Write(data)
}

// zipDir builds an in-memory zip of every file under root (folders are small and
// bounded), so a mid-walk read error becomes a clean error instead of a silently
// truncated archive. Symlinks are skipped. Shared by project/template downloads.
func zipDir(root string) ([]byte, error) {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	err := walkRoot(root, func(fsys fs.FS, rel string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || d.Type()&fs.ModeSymlink != 0 {
			return err
		}
		fw, err := zw.Create(rel)
		if err != nil {
			return err
		}
		data, err := fs.ReadFile(fsys, rel)
		if err != nil {
			return err
		}
		_, err = fw.Write(data)
		return err
	})
	if err == nil {
		err = zw.Close()
	} else {
		_ = zw.Close()
	}
	if err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func (s *Server) runProjectCompose(w http.ResponseWriter, r *http.Request, fn func(ctx context.Context, dir, slug string, env []string) (string, error), action string) {
	p, ok := s.loadProject(w, r)
	if !ok {
		return
	}
	release, ok := projectOpOrConflict(w, p.ID, "a "+action)
	if !ok {
		return
	}
	defer release()
	if !docker.ComposeAvailable(r.Context()) {
		writeErr(w, http.StatusPreconditionFailed, "the `docker compose` CLI is not available on the host running Docker Commander")
		return
	}
	if err := s.requireHostAccess(r, p.HostID); err != nil {
		writeErr(w, http.StatusForbidden, err.Error())
		return
	}
	dir := s.projectRoot(p.ID)
	env, cleanup, err := s.projectComposeEnv(r.Context(), p, dir)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	defer cleanup()
	out, err := fn(r.Context(), dir, p.Slug, env)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": err.Error(), "output": out})
		return
	}
	s.auditProject(r, p, "project."+action, "")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "output": out})
}

// validateHostID rejects a project's target host id that doesn't exist or is
// disabled (0 = the local daemon, always valid).
func (s *Server) validateHostID(ctx context.Context, id int64) error {
	if id == 0 {
		return nil
	}
	h, err := s.store.HostByID(ctx, id)
	if err != nil {
		return errors.New("unknown host")
	}
	if h.Disabled {
		return errors.New("that host is disabled")
	}
	return nil
}

// requireHostAccess authorises a project operation against the host the project
// targets. Two rules apply.
//
// First, targeting a NON-local host needs the "hosts" section too — otherwise a
// user with only "projects" could deploy to / tear down workloads on a host they
// can't otherwise see (a cross-section escalation).
//
// Second, the caller's "projects" grant must actually reach that host. This is
// the one place the permissions middleware cannot do it for us: a project names
// its host in its own record, not in ?host=, so the middleware saw host 0 and
// only checked the section. Without this call a role scoped to staging could
// deploy a project that points at production.
//
// Local (hostID 0) is always allowed; admins bypass via checkAccess.
func (s *Server) requireHostAccess(r *http.Request, hostID int64) error {
	if hostID == 0 {
		return nil
	}
	claims, ok := auth.ClaimsFrom(r.Context())
	if !ok {
		return errors.New("unauthorized")
	}
	u, err := s.store.UserByID(r.Context(), claims.UserID)
	if err != nil {
		return errors.New("unauthorized")
	}
	if s.checkAccess(r.Context(), u, "hosts", false, hostID) != nil {
		return errors.New("deploying to a remote host requires the \"hosts\" permission")
	}
	return s.checkAccess(r.Context(), u, "projects", isWriteRequest(r), hostID)
}

// requireSectionOnHost checks one section against one Docker host, for handlers
// that resolve the host from a record rather than from ?host=.
//
// Deliberately does NOT also demand the "hosts" section, which is what separates
// it from requireHostAccess. That extra requirement belongs to projects, where
// reaching a remote host means acting on it. For data that is merely scoped by
// host — an alert, say — it would be wrong: a user whose grant is scoped to a
// remote host already sees that host's alerts in the feed without holding
// "hosts", so requiring it here would show them an alert they then could not
// acknowledge.
func (s *Server) requireSectionOnHost(r *http.Request, section string, write bool, hostID int64) error {
	claims, ok := auth.ClaimsFrom(r.Context())
	if !ok {
		return errors.New("unauthorized")
	}
	u, err := s.store.UserByID(r.Context(), claims.UserID)
	if err != nil {
		return errors.New("unauthorized")
	}
	return s.checkAccess(r.Context(), u, section, write, hostID)
}

// requireHostsPermission gates actions whose authority is really about the remote
// host rather than the project — currently only opting a project into mounting
// paths that live on that host.
func (s *Server) requireHostsPermission(r *http.Request, hostID int64) error {
	claims, ok := auth.ClaimsFrom(r.Context())
	if !ok {
		return errors.New("unauthorized")
	}
	u, err := s.store.UserByID(r.Context(), claims.UserID)
	if err != nil {
		return errors.New("unauthorized")
	}
	if s.checkAccess(r.Context(), u, "hosts", true, hostID) != nil {
		return errors.New("allowing host paths on a remote deploy requires write access to the \"hosts\" section")
	}
	return nil
}

// boolWord renders a flag for the audit detail column.
func boolWord(b bool) string {
	if b {
		return "enabled"
	}
	return "disabled"
}

// projectComposeEnv resolves the `docker compose` environment for a project's
// target host (host TLS vars only, for a remote one) PLUS the project's
// secrets as their masked placeholders — every caller of this function only
// parses/tears down the compose file (down, restart, force-delete,
// retarget's teardown), never deploys it, so a real value is never needed,
// only that ${NAME} interpolation succeeds instead of failing a required
// (`${NAME:?...}`) variable. The returned cleanup must always be called (it
// removes any materialised TLS certs).
func (s *Server) projectComposeEnv(ctx context.Context, p *store.Project, dir string) ([]string, func(), error) {
	noop := func() {}
	var env []string
	var cleanup func() = noop
	if h, err := s.projectHost(ctx, p); err != nil {
		return nil, noop, err
	} else if h != nil {
		hostEnv, hostCleanup, err := docker.ComposeHostEnv(h)
		if err != nil {
			return nil, noop, err
		}
		env, cleanup = hostEnv, hostCleanup
	}
	_, masked, _, err := s.projectSecretEnvs(ctx, p.ID)
	if err != nil {
		cleanup()
		return nil, noop, err
	}
	return append(env, masked...), cleanup, nil
}

// projectHost resolves a project's target host, or (nil, nil) for the local
// daemon. A missing or disabled host is an error the caller surfaces as-is.
func (s *Server) projectHost(ctx context.Context, p *store.Project) (*store.Host, error) {
	if p.HostID == 0 {
		return nil, nil
	}
	h, err := s.store.HostByID(ctx, p.HostID)
	if errors.Is(err, store.ErrNotFound) {
		return nil, errors.New("the project's target host no longer exists — set one in the project settings")
	}
	if err != nil {
		return nil, err
	}
	if h.Disabled {
		return nil, fmt.Errorf("host %q is disabled", h.Name)
	}
	return h, nil
}

// projectDeployEnv resolves the environment plus any compose override needed to
// deploy a project. A remote daemon can't see the project's host-path bind
// mounts, so each bind whose source lives inside the project folder is shipped to
// a seeded named volume on that host and repointed by a generated override; binds
// pointing outside the project folder are refused rather than mounted blind on
// the remote. Returns the extra `-f` files (empty for a local deploy), a note to
// show the user, a cleanup that must always be called, and a seed.
//
// seed performs the one mutating, remote-side step (copying the project's bind
// sources into their seeded volumes) and is deliberately NOT run here — it
// is nil when there is nothing to seed (local deploy, or a remote deploy with
// no internal binds). Every caller MUST run its policy check against the env
// and files this returns and only run the seed after that check passes: the
// resolved env/files (and the override file's content) never depend on the
// seed having run, so a policy-blocked deploy/restore never mutates the
// remote host at all — see the callers in project_handlers.go,
// project_revisions_handlers.go and mcp_projects.go.
//
// The project's secrets are appended as real, decrypted "NAME=value" env
// last — this is the one path that must receive the real value, since it's
// what an actual deploy runs with.
//
// profiles is the set the CALLER is about to deploy/restore with — it must
// be used to resolve bind classification below, not nil/none: Compose omits
// a service gated behind an inactive profile from a zero-profile `compose
// config`, so a bind mount on a profiled service would otherwise go
// unclassified (neither internal nor external) whenever that profile is the
// one actually being activated, silently skipping both the seed/override
// step AND the external-bind opt-in refusal for that service's mount.
func (s *Server) projectDeployEnv(ctx context.Context, p *store.Project, dir string, profiles []string) (env, files []string, note string, cleanup func(), seed *projectSeed, err error) {
	env, files, note, cleanup, seed, err = s.projectDeployEnvBase(ctx, p, dir, profiles)
	if err != nil {
		return env, files, note, cleanup, seed, err
	}
	real, _, _, serr := s.projectSecretEnvs(ctx, p.ID)
	if serr != nil {
		cleanup()
		return nil, nil, "", func() {}, nil, serr
	}
	env = append(env, real...)
	// Credentials stored under Registries, so `compose` can pull private images.
	// This runs for every target host: even for a remote one, the compose CLI runs
	// here and hands the credentials to the remote daemon.
	regEnv, regCleanup, warnings, rerr := s.composeRegistryEnv(ctx)
	if rerr != nil {
		cleanup()
		return nil, nil, "", func() {}, nil, rerr
	}
	hostCleanup := cleanup
	cleanup = func() { regCleanup(); hostCleanup() }
	env = append(env, regEnv...)
	for _, w := range warnings {
		if note != "" {
			note += "\n"
		}
		note += w
	}
	return env, files, note, cleanup, seed, nil
}

// composeRegistryEnv is the `docker compose` env that makes it log in with the
// credentials stored under Registries, plus warnings for the deploy's output.
// See docker.ComposeRegistryEnv.
func (s *Server) composeRegistryEnv(ctx context.Context) ([]string, func(), []string, error) {
	return docker.RegistryEnvFromStore(ctx, s.store)
}

func (s *Server) projectDeployEnvBase(ctx context.Context, p *store.Project, dir string, profiles []string) (env, files []string, note string, cleanup func(), seed *projectSeed, err error) {
	noop := func() {}
	h, err := s.projectHost(ctx, p)
	if err != nil {
		return nil, nil, "", noop, nil, err
	}
	if h == nil || h.Kind == "" || h.Kind == "local" {
		env, cleanup, err = s.projectComposeEnv(ctx, p, dir)
		return env, nil, "", cleanup, nil, err
	}
	// Fail closed: without a resolved config we can't prove which paths this
	// project would mount on the remote host, so don't deploy at all. Only
	// the masked placeholder is needed here — this classifies bind mounts,
	// it doesn't need a real secret value, just successful interpolation.
	_, preflightMasked, _, err := s.projectSecretEnvs(ctx, p.ID)
	if err != nil {
		return nil, nil, "", noop, nil, err
	}
	cfgJSON, err := docker.ComposeConfigJSONFiles(ctx, dir, p.Slug, profiles, preflightMasked, nil)
	if err != nil {
		return nil, nil, "", noop, nil, fmt.Errorf("cannot validate the compose file for remote deploy: %v", err)
	}
	internal, external, err := docker.ClassifyProjectBinds(cfgJSON, dir)
	if err != nil {
		return nil, nil, "", noop, nil, fmt.Errorf("cannot inspect the project's bind mounts: %v", err)
	}
	// Binds from outside the project folder address paths on the remote host, so
	// they're refused unless the project was explicitly opted in (which needs the
	// "hosts" permission). Opted in, they're passed through untouched — we can't
	// ship what we can't see — and the note tells the user exactly which ones.
	if len(external) > 0 && !p.AllowRemoteHostPaths {
		return nil, nil, "", noop, nil, fmt.Errorf("remote deploy to %q refuses bind mounts from outside the project folder, because they would mount paths on the remote host: %s — enable \"allow host paths\" in the project's settings if that is intended", h.Name, joinBinds(external))
	}
	if env, cleanup, err = docker.ComposeHostEnv(h); err != nil {
		return nil, nil, "", noop, nil, err
	}
	if len(internal) == 0 {
		// Nothing to ship, but any passed-through host paths still need saying.
		return env, nil, remoteBindNote(nil, external), cleanup, nil, nil
	}
	// BindOverrideJSON only needs the bind CLASSIFICATION (source/target/slug),
	// never the seeded volume's actual content, so it — and everything the
	// policy check resolves from it — can be computed before any remote
	// write happens.
	ov, err := docker.BindOverrideJSON(p.Slug, internal)
	if err != nil {
		cleanup()
		return nil, nil, "", noop, nil, err
	}
	// Keep the override outside the project folder so it never shows up in the
	// user's file tree or a .zip export.
	f, err := os.CreateTemp("", "dc-bind-override-*.json")
	if err != nil {
		cleanup()
		return nil, nil, "", noop, nil, err
	}
	path := f.Name()
	_, werr := f.Write(ov)
	cerr := f.Close()
	if werr == nil {
		werr = cerr
	}
	if werr != nil {
		_ = os.Remove(path)
		cleanup()
		return nil, nil, "", noop, nil, werr
	}
	tlsCleanup := cleanup
	cleanup = func() { _ = os.Remove(path); tlsCleanup() }
	seed = &projectSeed{s: s, hostID: p.HostID, hostName: h.Name, slug: p.Slug, dir: dir, binds: internal}
	return env, []string{p.ComposeFile, path}, remoteBindNote(internal, external), cleanup, seed, nil
}

// projectSeed copies a remote project's bind-mounted files into the volumes
// that stand in for them on the target host.
type projectSeed struct {
	s        *Server
	hostID   int64
	hostName string
	slug     string
	dir      string
	binds    []docker.ProjectBind
}

// Run seeds the volumes. A deploy's seed: the new files are what is wanted
// whether or not `up` then succeeds.
func (ps *projectSeed) Run(ctx context.Context) error {
	if err := ps.s.docker.SeedProjectBinds(ctx, ps.hostID, ps.dir, ps.slug, ps.binds); err != nil {
		return fmt.Errorf("copying the project files to %q failed: %v", ps.hostName, err)
	}
	return nil
}

// RunUndoable seeds like Run after saving what the volumes held, for a
// restore, which promises that a failure leaves everything as it was. undo
// puts the saved content back; done drops the saved copy and must always be
// called. If the seed itself fails part-way, the volumes are put back before
// it returns.
func (ps *projectSeed) RunUndoable(ctx context.Context) (undo func(context.Context) error, done func(), err error) {
	snap, err := ps.s.docker.SnapshotSeedVolumes(ctx, ps.hostID, ps.slug, ps.binds)
	if err != nil {
		return nil, nil, fmt.Errorf("saving the volumes on %q before the restore failed, nothing was changed: %v", ps.hostName, err)
	}
	done = func() { snap.Discard(context.Background()) }
	if err := ps.Run(ctx); err != nil {
		defer done()
		if rerr := snap.Restore(context.WithoutCancel(ctx)); rerr != nil {
			return nil, nil, fmt.Errorf("%v; putting the volumes back also failed: %v", err, rerr)
		}
		return nil, nil, fmt.Errorf("%v; the volumes were put back", err)
	}
	return snap.Restore, done, nil
}

// joinBinds renders binds for a user-facing error message.
func joinBinds(binds []docker.ProjectBind) string {
	out := make([]string, 0, len(binds))
	for _, b := range binds {
		out = append(out, b.String())
	}
	return strings.Join(out, "; ")
}

// remoteBindNote spells out what a remote deploy did with the project's bind
// mounts: which paths were copied (a snapshot, not a live mount), and which were
// passed through to the remote host's own filesystem because the project opted in.
// Returns "" when there was nothing of either kind to report.
func remoteBindNote(copied, passedThrough []docker.ProjectBind) string {
	var parts []string
	if len(copied) > 0 {
		paths := uniqueRels(copied)
		parts = append(parts, fmt.Sprintf(
			"Copied %d bind-mounted path(s) to volumes on the remote host: %s. This is a snapshot taken now, not a live mount — edits to the project files need a redeploy, and writes inside the container stay on the remote host.",
			len(paths), strings.Join(paths, ", ")))
	}
	if len(passedThrough) > 0 {
		parts = append(parts, fmt.Sprintf(
			"WARNING: %d bind mount(s) point outside the project folder and were mounted from the REMOTE host's own filesystem, because this project allows host paths: %s. Their contents are whatever exists on that host — nothing was copied.",
			len(passedThrough), joinBinds(passedThrough)))
	}
	return strings.Join(parts, "\n\n")
}

// uniqueRels lists each distinct project-relative path once (two services can
// share one bind source).
func uniqueRels(binds []docker.ProjectBind) []string {
	out := make([]string, 0, len(binds))
	seen := map[string]bool{}
	for _, b := range binds {
		if !seen[b.Rel] {
			seen[b.Rel] = true
			out = append(out, b.Rel)
		}
	}
	return out
}

// loadProject resolves {id} to a project, writing the error response on failure.
func (s *Server) loadProject(w http.ResponseWriter, r *http.Request) (*store.Project, bool) {
	id, err := projectID(r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "invalid project id")
		return nil, false
	}
	return s.loadProjectByID(w, r, id, isWriteRequest(r))
}

// loadProjectByID is loadProject for a project named somewhere other than the
// {id} path segment — a request body, say. Everything loadProject says below
// about host scope applies: a record addressed in the body escapes the
// middleware exactly like one in the path, because the middleware only ever sees
// `?host=`. write says whether the caller is about to change the project (or act
// on its host) or only read it; copying its files elsewhere is a read.
func (s *Server) loadProjectByID(w http.ResponseWriter, r *http.Request, id int64, write bool) (*store.Project, bool) {
	p, err := s.store.ProjectByID(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		writeErr(w, http.StatusNotFound, "project not found")
		return nil, false
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return nil, false
	}
	// Authorize against the host this project targets, not against host 0.
	//
	// The permissions middleware only ever saw `?host=` — absent here — so it
	// checked the `projects` section against host 0, which every grant satisfies.
	// The host a project acts on lives in the record, so resolving the id has to
	// be the moment it is checked; every {id} route funnels through here, which is
	// why the check belongs here rather than in each handler.
	//
	// A project's files are its compose file and its sidecars: credentials, in
	// practice. Reading them discloses the target host's workloads, and writing
	// them is stored code execution — the next authorized deploy runs whatever is
	// on disk. So reads are scoped too, not just writes.
	//
	// Visibility and permission are answered separately, and the difference is
	// deliberate. No read access to that host → the project must be
	// indistinguishable from one that does not exist, or the id space becomes a
	// directory of what runs where. Visible but read-only → 403, because telling
	// an operator who can see the project that it vanished is a lie that costs
	// support time and hides nothing (they can already read it).
	if err := s.requireSectionOnHost(r, "projects", false, p.HostID); err != nil {
		writeErr(w, http.StatusNotFound, "project not found")
		return nil, false
	}
	if write {
		if err := s.requireSectionOnHost(r, "projects", true, p.HostID); err != nil {
			writeErr(w, http.StatusForbidden, "read-only")
			return nil, false
		}
	}
	return p, true
}

// projectDeployed reports whether a stack with this slug currently exists on the
// local daemon.
func (s *Server) projectDeployed(r *http.Request, slug string, hostID int64) bool {
	stacks, err := s.docker.ListStacks(r.Context(), hostID)
	if err != nil {
		return false
	}
	for _, st := range stacks {
		if st.Project == slug {
			return true
		}
	}
	return false
}

// safeJoin resolves a user-supplied relative file name to a path inside root,
// rejecting traversal, absolute paths and symlink escapes.
func safeJoin(root, name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", errors.New("missing file name")
	}
	if filepath.IsAbs(name) {
		return "", errors.New("absolute paths are not allowed")
	}
	clean := filepath.Clean(name)
	if clean == ".." || strings.HasPrefix(clean, ".."+string(os.PathSeparator)) {
		return "", errors.New("path traversal is not allowed")
	}
	full := filepath.Join(root, clean)
	if full != root && !strings.HasPrefix(full, root+string(os.PathSeparator)) {
		return "", errors.New("invalid file path")
	}
	// Reject a symlink anywhere along the path escaping the sandbox — not just at
	// the final component, but any parent dir too (e.g. config -> /etc). Resolve
	// the deepest part that already exists and confirm it still lives under root.
	if err := assertWithinRoot(root, full); err != nil {
		return "", err
	}
	return full, nil
}

// assertWithinRoot resolves symlinks in the existing portion of p and verifies
// the result stays inside root. The non-existent tail (yet-to-be-created dirs/
// files) is composed of literal, traversal-free names, so once the deepest
// existing ancestor resolves within root the full path is safe.
func assertWithinRoot(root, p string) error {
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return err
	}
	for cur := p; ; {
		resolved, err := filepath.EvalSymlinks(cur)
		if err == nil {
			if resolved != realRoot && !strings.HasPrefix(resolved, realRoot+string(os.PathSeparator)) {
				return errors.New("path escapes the project directory")
			}
			return nil
		}
		if !os.IsNotExist(err) {
			return err
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return errors.New("path escapes the project directory")
		}
		cur = parent
	}
}

// countFiles counts regular files under root.
func countFiles(root string) (int, error) {
	n := 0
	err := walkRoot(root, func(_ fs.FS, _ string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			n++
		}
		return err
	})
	return n, err
}

// slugify turns a display name into a compose-legal project name
// (^[a-z0-9][a-z0-9_-]*$). Diacritics are transliterated to ASCII (NFD then drop
// the combining marks) so accented letters become their base form (š→s, í→i,
// ů→u) instead of being dropped — e.g. "Další projekt" → "dalsi-projekt".
func slugify(name string) string {
	var b strings.Builder
	prevDash := false
	for _, r := range norm.NFD.String(strings.ToLower(strings.TrimSpace(name))) {
		switch {
		case unicode.Is(unicode.Mn, r):
			// combining mark left over from NFD — drop it, keep the base letter
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'):
			b.WriteRune(r)
			prevDash = false
		case r == ' ' || r == '-' || r == '_' || r == '.':
			if b.Len() > 0 && !prevDash {
				b.WriteByte('-')
				prevDash = true
			}
		}
	}
	s := strings.Trim(b.String(), "-")
	if s == "" {
		s = "project"
	}
	return s
}

func currentUsername(r *http.Request) string {
	if c, ok := auth.ClaimsFrom(r.Context()); ok {
		return c.Username
	}
	return ""
}

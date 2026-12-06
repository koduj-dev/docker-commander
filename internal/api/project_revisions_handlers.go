package api

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/koduj-dev/docker-commander/internal/docker"
	"github.com/koduj-dev/docker-commander/internal/store"
)

// Deployment revisions: an immutable history of every successful project
// deploy, so a bad change can be rolled back rather than hand-fixed. Each
// revision's metadata lives in the store; the actual files (compose +
// sidecars, exactly as they were) live on disk as a zip — see the schema
// comment in store.go for why. Diff and restore-preview reuse the exact same
// state-diff engine as the deploy preview (internal/docker/preview.go +
// deployfields.go): a revision's files parse to []ServiceSpec the same way a
// live project's do, so BuildDeployPreview/ExtendServiceComparison compare
// two revisions, or a revision against what's running, without new code.

// projectRevisionsDir is where a project's revision file snapshots live.
func (s *Server) projectRevisionsDir(projectID int64) string {
	return filepath.Join(s.cfg.DataDir, "project-revisions", strconv.FormatInt(projectID, 10))
}

func (s *Server) revisionZipPath(projectID int64, revision int) string {
	return filepath.Join(s.projectRevisionsDir(projectID), strconv.Itoa(revision)+".zip")
}

// captureRevision records a successful deploy: metadata in the store, and a
// zip snapshot of the project directory on disk. Errors are logged, never
// surfaced — the deploy itself already succeeded, and a revision-capture
// hiccup shouldn't turn a successful deploy into a user-facing failure (same
// stance as the "last deployed profiles" persistence next to this call).
//
// The row is inserted Valid=false and only flipped to true by
// SetRevisionValid once the snapshot has actually been written to a temp
// file and renamed into its final path — so a reader (in particular restore)
// never sees "valid" revision metadata whose file doesn't exist yet, or
// never ends up existing at all. A capture failure leaves the row in place,
// marked invalid with the reason, rather than silently claiming success or
// disappearing.
func (s *Server) captureRevision(ctx context.Context, p *store.Project, profiles []string, output, reason, author string) {
	rev := &store.ProjectRevision{
		ProjectID: p.ID, HostID: p.HostID, Profiles: profiles,
		Images: s.captureRevisionImages(ctx, p), Valid: false,
		ValidationError: "snapshot capture in progress",
		Output:          output, Author: author, Reason: reason,
	}
	if _, err := s.store.CreateRevision(ctx, rev); err != nil {
		log.Printf("project revision: record deploy for %q: %v", p.Slug, err)
		return
	}
	// A redeploy supersedes whatever drift was previously reviewed and
	// accepted: don't let an old ignore silently re-apply if the exact same
	// drift value coincidentally reappears later without a human looking at
	// it again (see docker.ChangeFingerprint / store.ClearDriftIgnores).
	if err := s.store.ClearDriftIgnores(ctx, p.ID); err != nil {
		log.Printf("project revision: clear drift ignores for %q: %v", p.Slug, err)
	}
	dir := s.projectRevisionsDir(p.ID)
	if err := os.MkdirAll(dir, projectDirMode); err != nil {
		s.failRevisionCapture(ctx, p, rev, "create snapshot dir: "+err.Error())
		return
	}
	data, err := zipDir(s.projectRoot(p.ID))
	if err != nil {
		s.failRevisionCapture(ctx, p, rev, "build snapshot: "+err.Error())
		return
	}
	// Reading a revision applies the uploaded-zip limits (loadRevisionZip), so
	// a snapshot over them could never be diffed or restored. Don't keep one:
	// the revision stays in the history, marked not restorable, with why.
	if err := docker.CheckZip(bytes.NewReader(data), int64(len(data))); err != nil {
		s.failRevisionCapture(ctx, p, rev, "snapshot not kept, so this revision can't be restored: the project folder is over the revision limit ("+err.Error()+")")
		return
	}
	tmp, err := os.CreateTemp(dir, ".revision-*.zip.tmp")
	if err != nil {
		s.failRevisionCapture(ctx, p, rev, "create snapshot temp file: "+err.Error())
		return
	}
	tmpPath := tmp.Name()
	_, werr := tmp.Write(data)
	if serr := tmp.Sync(); werr == nil {
		werr = serr
	}
	if cerr := tmp.Close(); werr == nil {
		werr = cerr
	}
	if werr != nil {
		_ = os.Remove(tmpPath)
		s.failRevisionCapture(ctx, p, rev, "write snapshot: "+werr.Error())
		return
	}
	if err := os.Rename(tmpPath, s.revisionZipPath(p.ID, rev.Revision)); err != nil {
		_ = os.Remove(tmpPath)
		s.failRevisionCapture(ctx, p, rev, "publish snapshot: "+err.Error())
		return
	}
	if err := s.store.SetRevisionValid(ctx, rev.ID, true, ""); err != nil {
		log.Printf("project revision: mark %q rev %d valid: %v", p.Slug, rev.Revision, err)
	}
}

// failRevisionCapture records why a revision's snapshot could never be
// published — logged for the operator, and persisted on the row itself
// (still Valid=false from the initial insert) so ListRevisions/restore can
// explain the gap instead of silently offering a revision with no file.
func (s *Server) failRevisionCapture(ctx context.Context, p *store.Project, rev *store.ProjectRevision, msg string) {
	log.Printf("project revision: %q rev %d: %s", p.Slug, rev.Revision, msg)
	if err := s.store.SetRevisionValid(ctx, rev.ID, false, msg); err != nil {
		log.Printf("project revision: record capture failure for %q rev %d: %v", p.Slug, rev.Revision, err)
	}
}

// captureRevisionImages resolves, per service currently running for p, the
// image reference and (best-effort) the digest actually running right now —
// what a later restore needs in order to pin back to the exact image that
// ran then, since a mutable tag may have moved on by the time anyone rolls
// back. A service whose digest can't be determined (never pulled from a
// registry, host briefly unreachable) is still recorded by reference alone.
func (s *Server) captureRevisionImages(ctx context.Context, p *store.Project) []store.RevisionImage {
	out := []store.RevisionImage{}
	stacks, err := s.docker.ListStacks(ctx, p.HostID)
	if err != nil {
		return out
	}
	for i := range stacks {
		if stacks[i].Project != p.Slug {
			continue
		}
		seen := map[string]bool{}
		for _, c := range stacks[i].Containers {
			if c.Service == "" || seen[c.Service] {
				continue
			}
			seen[c.Service] = true
			img := store.RevisionImage{Service: c.Service, Image: c.Image}
			if d, derr := s.docker.RunningImageDigest(ctx, p.HostID, c.ID, c.Image); derr == nil {
				img.Digest = d
			}
			out = append(out, img)
		}
		break
	}
	return out
}

// handleListRevisions lists every revision for a project, newest first.
func (s *Server) handleListRevisions(w http.ResponseWriter, r *http.Request) {
	p, ok := s.loadProject(w, r)
	if !ok {
		return
	}
	list, err := s.store.ListRevisions(r.Context(), p.ID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, list)
}

// revisionNumber parses the {rev} route param.
func revisionNumber(r *http.Request) (int, error) {
	return strconv.Atoi(chi.URLParam(r, "rev"))
}

// handleGetRevision returns one revision's metadata.
func (s *Server) handleGetRevision(w http.ResponseWriter, r *http.Request) {
	p, ok := s.loadProject(w, r)
	if !ok {
		return
	}
	n, err := revisionNumber(r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "invalid revision number")
		return
	}
	rev, err := s.store.RevisionByNumber(r.Context(), p.ID, n)
	if errors.Is(err, store.ErrNotFound) {
		writeErr(w, http.StatusNotFound, "revision not found")
		return
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, rev)
}

// loadRevisionZip reads and opens a revision's on-disk file snapshot.
func (s *Server) loadRevisionZip(p *store.Project, revision int) (*zip.Reader, error) {
	data, err := os.ReadFile(s.revisionZipPath(p.ID, revision))
	if err != nil {
		return nil, fmt.Errorf("this revision's file snapshot could not be read: %w", err)
	}
	// The snapshot is ours, but its contents are the project's files: size
	// the directory up like any other zip before zip.NewReader allocates it.
	if err := docker.CheckZip(bytes.NewReader(data), int64(len(data))); err != nil {
		if errors.Is(err, docker.ErrArchiveTooManyEntries) {
			return nil, fmt.Errorf("this revision's file snapshot is over the limit for a zip, so it can't be diffed or restored: %w", err)
		}
		return nil, fmt.Errorf("this revision's file snapshot can't be opened: %w", err)
	}
	return zip.NewReader(bytes.NewReader(data), int64(len(data)))
}

// revisionServiceSpecs extracts a revision's zip to a scratch dir and
// resolves it with the compose CLI, exactly like validating an unsaved
// editor buffer (overlayProject) — a revision's snapshot is read this way
// rather than storing a second, potentially-stale copy of the resolved
// config (see the project_revisions schema comment in store.go).
func (s *Server) revisionServiceSpecs(ctx context.Context, p *store.Project, revision int) ([]docker.ServiceSpec, error) {
	zr, err := s.loadRevisionZip(p, revision)
	if err != nil {
		return nil, err
	}
	tmp, err := os.MkdirTemp("", "dc-revision-*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp)
	extractZipToDir(zr, tmp)
	_, masked, _, serr := s.projectSecretEnvs(ctx, p.ID)
	if serr != nil {
		return nil, serr
	}
	cfgJSON, err := docker.ComposeConfigJSONFiles(ctx, tmp, p.Slug, nil, masked, nil)
	if err != nil {
		return nil, fmt.Errorf("revision %d no longer resolves as valid compose: %w", revision, err)
	}
	specs, err := docker.ParseComposeServices(cfgJSON)
	if err != nil {
		return nil, err
	}
	// A relative bind mount resolves to an absolute path anchored to tmp — a
	// fresh, different directory every call — so rebase it to where the
	// project's real files live before this is compared against anything
	// (the live container's actual mount source, or another revision's own
	// throwaway extraction dir). See RebaseBindSources.
	docker.RebaseBindSources(specs, tmp, s.projectRoot(p.ID))
	return specs, nil
}

// handleRevisionDiff compares one revision's services against either another
// revision (?against=<n>) or, by default, what's actually running right now
// — the same BuildDeployPreview/ExtendServiceComparison the deploy preview
// uses, so the UI can render either with the identical component.
func (s *Server) handleRevisionDiff(w http.ResponseWriter, r *http.Request) {
	p, ok := s.loadProject(w, r)
	if !ok {
		return
	}
	n, err := revisionNumber(r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "invalid revision number")
		return
	}
	resolved, err := s.revisionServiceSpecs(r.Context(), p, n)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"valid": false, "error": err.Error()})
		return
	}

	var running []docker.ServiceSpec
	against := strings.TrimSpace(r.URL.Query().Get("against"))
	if against == "" || strings.EqualFold(against, "current") {
		var containers []docker.StackContainer
		if stacks, serr := s.docker.ListStacks(r.Context(), p.HostID); serr == nil {
			for i := range stacks {
				if stacks[i].Project == p.Slug {
					containers = stacks[i].Containers
					break
				}
			}
		}
		_, _, secretValues, serr := s.projectSecretEnvs(r.Context(), p.ID)
		if serr != nil {
			writeErr(w, http.StatusInternalServerError, serr.Error())
			return
		}
		running = s.docker.LiveServices(r.Context(), p.HostID, containers)
		s.maskLiveSecrets(running, secretValues)
	} else {
		otherN, err := strconv.Atoi(against)
		if err != nil {
			writeErr(w, http.StatusBadRequest, "against must be a revision number or \"current\"")
			return
		}
		running, err = s.revisionServiceSpecs(r.Context(), p, otherN)
		if err != nil {
			writeJSON(w, http.StatusOK, map[string]any{"valid": false, "error": err.Error()})
			return
		}
	}

	prev := docker.BuildDeployPreview(resolved, running)
	docker.ExtendServiceComparison(&prev, resolved, running)
	writeJSON(w, http.StatusOK, map[string]any{
		"valid": true, "services": prev.Services, "running": prev.Running,
		"changes": prev.Changes, "unchanged": prev.Unchanged,
	})
}

// buildDigestPinOverride returns a minimal compose override pinning each
// service with a recorded digest to that exact image — so restoring an old
// revision redeploys what actually ran then, not whatever a mutable tag
// resolves to today. "" means nothing to pin (no digests were ever
// recorded, e.g. every image was local-only). Safe to build as a plain
// string: service names and image references are compose/registry
// identifiers ([A-Za-z0-9._/-] plus '@'/':'), none of which need YAML
// quoting.
func buildDigestPinOverride(images []store.RevisionImage) string {
	var b strings.Builder
	for _, img := range images {
		if img.Digest == "" || img.Service == "" || img.Image == "" {
			continue
		}
		repo := img.Image
		if i := strings.IndexByte(repo, '@'); i >= 0 {
			repo = repo[:i]
		}
		if b.Len() == 0 {
			b.WriteString("services:\n")
		}
		fmt.Fprintf(&b, "  %s:\n    image: %s@%s\n", img.Service, repo, img.Digest)
	}
	return b.String()
}

// handleRestoreRevision rolls a project back to an earlier revision. Every
// validation — the snapshot still resolving as compose, the digest-pin
// override, policy — runs against a sibling staging copy of the project
// directory; the live project directory is only ever touched by a single
// atomic rename once all of that has already passed, with the previous
// contents kept as a backup until the subsequent deploy itself succeeds. Any
// failure at any point — including the deploy call — restores exactly what
// was there before, so a refused or failed restore can never leave the
// project's files disagreeing with what's actually running. Pins any
// service with a recorded digest to that exact image, uses the revision's
// own profiles, and re-uses the project's normal deploy path (so a remote
// host's bind-override machinery still applies unchanged). For a remote
// project that seeds volumes, what they held is saved first and put back on
// any failure after the seed. Otherwise named volumes are never touched. The
// restore itself becomes a new revision — history only grows forward.
func (s *Server) handleRestoreRevision(w http.ResponseWriter, r *http.Request) {
	p, ok := s.loadProject(w, r)
	if !ok {
		return
	}
	if err := s.requireHostAccess(r, p.HostID); err != nil {
		writeErr(w, http.StatusForbidden, err.Error())
		return
	}
	release, ok := projectOpOrConflict(w, p.ID, "a restore")
	if !ok {
		return
	}
	defer release()
	if !docker.ComposeAvailable(r.Context()) {
		writeErr(w, http.StatusPreconditionFailed, "the `docker compose` CLI is not available on the host running Docker Commander")
		return
	}
	n, err := revisionNumber(r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "invalid revision number")
		return
	}
	rev, err := s.store.RevisionByNumber(r.Context(), p.ID, n)
	if errors.Is(err, store.ErrNotFound) {
		writeErr(w, http.StatusNotFound, "revision not found")
		return
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if !rev.Valid {
		msg := "revision " + strconv.Itoa(n) + " has no usable file snapshot"
		if rev.ValidationError != "" {
			msg += ": " + rev.ValidationError
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": msg})
		return
	}
	var body struct {
		Reason string `json:"reason"`
		// ConfirmPolicyWarnings acknowledges any warn-mode policy violation
		// found on the compose model this revision restores — see
		// policyCheckOrRefuse. It never affects a block-mode violation, which
		// has no per-restore override.
		ConfirmPolicyWarnings bool `json:"confirmPolicyWarnings"`
	}
	_ = decodeJSON(r, &body)

	zr, err := s.loadRevisionZip(p, n)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}

	root := s.projectRoot(p.ID)
	staging := root + ".restore-staging"
	backup := root + ".restore-backup"
	// Clear any leftovers from a previous attempt that crashed mid-way —
	// both are scratch state, never the live project.
	_ = os.RemoveAll(staging)
	_ = os.RemoveAll(backup)
	if err := os.MkdirAll(staging, projectDirMode); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer os.RemoveAll(staging) // no-op once it's been renamed away below
	extractZipToDir(zr, staging)
	_, restoreMasked, _, serr := s.projectSecretEnvs(r.Context(), p.ID)
	if serr != nil {
		writeErr(w, http.StatusInternalServerError, serr.Error())
		return
	}
	if out, verr := docker.ComposeConfigEnv(r.Context(), staging, p.Slug, restoreMasked); verr != nil {
		msg := strings.TrimSpace(out)
		if msg == "" {
			msg = verr.Error()
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": "revision " + strconv.Itoa(n) + " no longer validates: " + msg})
		return
	}

	env, files, note, cleanup, seed, err := s.projectDeployEnv(r.Context(), p, staging, rev.Profiles)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	// A plain `defer cleanup()` would capture today's value of cleanup right
	// here — before the digest-pin block below can reassign it to a wrapper
	// that also removes the pin file — and so run the wrong (stale) cleanup.
	// Deferring a closure that calls whatever `cleanup` holds at return time
	// fixes that.
	defer func() { cleanup() }()
	if pin := buildDigestPinOverride(rev.Images); pin != "" {
		pf, perr := os.CreateTemp("", "dc-rollback-pin-*.yml")
		if perr != nil {
			writeErr(w, http.StatusInternalServerError, "preparing the digest pin override failed: "+perr.Error())
			return
		}
		pinPath := pf.Name()
		_, werr := pf.WriteString(pin)
		cerr := pf.Close()
		if werr != nil || cerr != nil {
			_ = os.Remove(pinPath)
			writeErr(w, http.StatusInternalServerError, "preparing the digest pin override failed")
			return
		}
		// A pin override that can't be built is fatal, not skipped: silently
		// deploying unpinned would let a mutable tag pull today's image
		// instead of the digest this revision recorded, while restore still
		// reports success as though the exact prior state came back.
		prevCleanup := cleanup
		cleanup = func() { _ = os.Remove(pinPath); prevCleanup() }
		if len(files) == 0 {
			files = []string{p.ComposeFile}
		}
		files = append(files, pinPath)
	}

	// Policy is evaluated against `staging` — BEFORE anything live is
	// touched: no remote seeding (seed(), below) and no swap of the local
	// project directory. staging holds exactly the files that will become
	// the live project root a few lines down, so this resolves the identical
	// compose model ComposeUpFiles will actually deploy; only the directory
	// it's read from differs, not its content. A block-mode violation (or an
	// un-confirmed warn) must refuse here, with nothing on disk or on any
	// remote host mutated yet — see the docker_socket_mount bypass and
	// remote-seed-before-policy-check findings this fixes.
	if resp, refused := s.policyCheckOrRefuse(r, p, staging, rev.Profiles, env, files, body.ConfirmPolicyWarnings, policyKindRestore); refused {
		writeJSON(w, http.StatusOK, resp)
		return
	}

	// Only now, after policy has passed, does any remote-side write happen —
	// see the seed doc comment on projectDeployEnv. A rejected restore never
	// reaches this line, so it never overwrites a live remote-mounted volume.
	//
	// The seed is undoable: what the volumes held is saved first, and every
	// failure below puts it back, so a failed restore leaves the running
	// containers' volumes as they were, not on the revision's files.
	undoSeed := func() string { return "" }
	if seed != nil {
		undo, done, err := seed.RunUndoable(r.Context())
		if err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		defer done()
		undoSeed = func() string {
			// Detached from the request: a client that gave up must not stop
			// the volumes being put back.
			if err := undo(context.WithoutCancel(r.Context())); err != nil {
				return " Putting the volumes on the host back FAILED, so they may hold the revision's files: " + err.Error()
			}
			return " The volumes on the host were put back."
		}
	}

	// Everything has validated and, for a remote project, been seeded —
	// only now does the live project directory get touched, via a rename
	// swap with the previous contents kept as `backup` until the deploy
	// below succeeds.
	_, statErr := os.Stat(root)
	rootExisted := statErr == nil
	if rootExisted {
		if err := os.Rename(root, backup); err != nil {
			writeErr(w, http.StatusInternalServerError, "could not stage the project swap: "+err.Error()+"."+undoSeed())
			return
		}
	}
	if err := os.Rename(staging, root); err != nil {
		if rootExisted {
			_ = os.Rename(backup, root)
		}
		writeErr(w, http.StatusInternalServerError, "could not activate the restored project: "+err.Error()+"."+undoSeed())
		return
	}
	swapCommitted := false
	defer func() {
		if swapCommitted {
			_ = os.RemoveAll(backup)
			return
		}
		// The deploy below failed after the swap — put the previous project
		// files back exactly as they were.
		_ = os.RemoveAll(root)
		if rootExisted {
			_ = os.Rename(backup, root)
		}
	}()

	// Restoring means going back to what ran then — rebuilding a `build:`
	// service against today's source would silently defeat that, so this
	// deploys whatever image is already available rather than rebuilding.
	out, err := docker.ComposeUpFiles(r.Context(), root, p.Slug, rev.Profiles, env, files, false)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": err.Error() + "." + undoSeed(), "output": out})
		return
	}
	swapCommitted = true
	if err := s.store.SetLastDeployedProfiles(r.Context(), p.ID, rev.Profiles); err != nil {
		log.Printf("project restore: persist last deployed profiles for %q: %v", p.Slug, err)
	}
	reason := body.Reason
	if reason == "" {
		reason = "restored from revision " + strconv.Itoa(n)
	}
	s.captureRevision(r.Context(), p, rev.Profiles, out, reason, currentUsername(r))
	s.auditProject(r, p, "project.revision.restore", strconv.Itoa(n))
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "output": out, "note": note})
}

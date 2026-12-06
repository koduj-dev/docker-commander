package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"

	"github.com/coder/websocket"

	"github.com/koduj-dev/docker-commander/internal/docker"
)

func (s *Server) handleListImages(w http.ResponseWriter, r *http.Request) {
	hostID, err := s.resolveHostID(r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "no host configured")
		return
	}
	imgs, err := s.docker.ListImages(r.Context(), hostID)
	if err != nil {
		writeErr(w, http.StatusBadGateway, "docker error: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, imgs)
}

// handleSearchImages backs image-name autocomplete: a Docker Hub repository
// search proxied through the selected host's daemon. Best-effort — any daemon/
// network error yields an empty list so the editor still offers local images.
func (s *Server) handleSearchImages(w http.ResponseWriter, r *http.Request) {
	// Best-effort throughout: a bad host param or a daemon/network error just
	// yields an empty list so the editor falls back to local-image suggestions.
	hostID, err := s.resolveHostID(r)
	if err != nil {
		writeJSON(w, http.StatusOK, []docker.ImageSearchResult{})
		return
	}
	res, err := s.docker.SearchImages(r.Context(), hostID, r.URL.Query().Get("q"), 25)
	if err != nil {
		writeJSON(w, http.StatusOK, []docker.ImageSearchResult{})
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// handleImageTags lists Docker Hub tags for a repository (?repo=), for tag
// autocomplete. Best-effort: errors and non-Hub repos return an empty list.
func (s *Server) handleImageTags(w http.ResponseWriter, r *http.Request) {
	tags, err := s.docker.ImageTags(r.Context(), r.URL.Query().Get("repo"))
	if err != nil {
		writeJSON(w, http.StatusOK, []string{})
		return
	}
	writeJSON(w, http.StatusOK, tags)
}

// handleScanImage runs a Trivy vulnerability scan of an image on the selected
// host's daemon. Results are returned live (not persisted). When Trivy isn't
// installed it returns {available:false} so the UI can prompt to install it.
func (s *Server) handleScanImage(w http.ResponseWriter, r *http.Request) {
	hostID, err := s.resolveHostID(r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "no host configured")
		return
	}
	ref := r.URL.Query().Get("ref")
	if ref == "" {
		writeErr(w, http.StatusBadRequest, "ref is required")
		return
	}
	if !docker.ValidImageRef(ref) {
		writeErr(w, http.StatusBadRequest, "invalid image reference")
		return
	}
	if !docker.TrivyAvailable(r.Context()) {
		writeJSON(w, http.StatusOK, map[string]any{"available": false,
			"error": "Trivy is not installed on the host running Docker Commander"})
		return
	}

	// Target the selected host's daemon (nil env = local).
	var env []string
	cleanup := func() {}
	if hostID != 0 {
		h, herr := s.store.HostByID(r.Context(), hostID)
		if herr != nil {
			writeErr(w, http.StatusBadRequest, "unknown host")
			return
		}
		env, cleanup, herr = docker.ComposeHostEnv(h)
		if herr != nil {
			writeJSON(w, http.StatusOK, map[string]any{"available": true, "ok": false, "error": herr.Error()})
			return
		}
	}
	defer cleanup()

	res, err := docker.ScanImage(r.Context(), env, ref)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"available": true, "ok": false, "error": err.Error()})
		return
	}
	s.audit(r, "image.scan", ref, "")
	writeJSON(w, http.StatusOK, map[string]any{"available": true, "ok": true, "result": res})
}

func (s *Server) handleRemoveImage(w http.ResponseWriter, r *http.Request) {
	hostID, err := s.resolveHostID(r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "no host configured")
		return
	}
	ref := r.URL.Query().Get("ref")
	if ref == "" {
		writeErr(w, http.StatusBadRequest, "ref is required")
		return
	}
	force := r.URL.Query().Get("force") == "1"
	changed, err := s.docker.RemoveImage(r.Context(), hostID, ref, force)
	if err != nil {
		// Surface the daemon's "image is in use" conflict so the UI can offer
		// a force retry instead of treating it as a hard failure.
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	s.audit(r, "image.remove", ref, "")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "changed": changed})
}

func (s *Server) handlePruneImages(w http.ResponseWriter, r *http.Request) {
	hostID, err := s.resolveHostID(r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "no host configured")
		return
	}
	res, err := s.docker.PruneImages(r.Context(), hostID)
	if err != nil {
		writeErr(w, http.StatusBadGateway, "docker error: "+err.Error())
		return
	}
	s.audit(r, "image.prune", "", "")
	writeJSON(w, http.StatusOK, res)
}

// handlePullImage upgrades to a WebSocket and streams pull progress as JSON
// text frames (server → browser only), mirroring the exec bridge. The image
// reference comes from the "ref" query parameter.
func (s *Server) handlePullImage(w http.ResponseWriter, r *http.Request) {
	hostID, err := s.resolveHostID(r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "no host configured")
		return
	}
	ref := r.URL.Query().Get("ref")
	if ref == "" {
		writeErr(w, http.StatusBadRequest, "ref is required")
		return
	}

	opts := &websocket.AcceptOptions{}
	if s.cfg.Dev {
		opts.InsecureSkipVerify = true
	}
	conn, sessCtx, stopWatch, err := s.acceptWS(w, r, opts)
	if err != nil {
		return
	}
	defer conn.CloseNow()
	defer stopWatch()

	ctx, cancel := context.WithCancel(sessCtx)
	defer cancel()

	send := func(p any) {
		if b, err := json.Marshal(p); err == nil {
			_ = conn.Write(ctx, websocket.MessageText, b)
		}
	}

	s.audit(r, "image.pull", ref, "")
	err = s.docker.PullImage(ctx, hostID, ref, func(p docker.PullProgress) {
		send(p)
	})
	if err != nil {
		send(map[string]any{"error": err.Error()})
		return
	}
	send(map[string]any{"done": true, "status": "Pull complete"})
}

// handlePushImage streams push progress over a WebSocket, mirroring pull.
func (s *Server) handlePushImage(w http.ResponseWriter, r *http.Request) {
	hostID, err := s.resolveHostID(r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "no host configured")
		return
	}
	ref := r.URL.Query().Get("ref")
	if ref == "" {
		writeErr(w, http.StatusBadRequest, "ref is required")
		return
	}

	opts := &websocket.AcceptOptions{}
	if s.cfg.Dev {
		opts.InsecureSkipVerify = true
	}
	conn, sessCtx, stopWatch, err := s.acceptWS(w, r, opts)
	if err != nil {
		return
	}
	defer conn.CloseNow()
	defer stopWatch()
	ctx, cancel := context.WithCancel(sessCtx)
	defer cancel()

	send := func(p any) {
		if b, err := json.Marshal(p); err == nil {
			_ = conn.Write(ctx, websocket.MessageText, b)
		}
	}
	s.audit(r, "image.push", ref, "")
	if err := s.docker.PushImage(ctx, hostID, ref, func(p docker.PullProgress) { send(p) }); err != nil {
		send(map[string]any{"error": err.Error()})
		return
	}
	send(map[string]any{"done": true, "status": "Push complete"})
}

// tagBody retags a local image under a new (often registry-qualified) name.
type tagBody struct {
	Source string `json:"source"`
	Target string `json:"target"`
}

func (s *Server) handleTagImage(w http.ResponseWriter, r *http.Request) {
	hostID, err := s.resolveHostID(r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "no host configured")
		return
	}
	var b tagBody
	if err := decodeJSON(r, &b); err != nil || b.Source == "" || b.Target == "" {
		writeErr(w, http.StatusBadRequest, "source and target are required")
		return
	}
	if err := s.docker.TagImage(r.Context(), hostID, b.Source, b.Target); err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	s.audit(r, "image.tag", b.Source, b.Target)
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// handleSaveImage streams one or more images as a downloadable tar archive
// (docker save format). Multiple ?ref= params bundle several images.
func (s *Server) handleSaveImage(w http.ResponseWriter, r *http.Request) {
	hostID, err := s.resolveHostID(r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "no host configured")
		return
	}
	refs := r.URL.Query()["ref"]
	if len(refs) == 0 {
		writeErr(w, http.StatusBadRequest, "ref is required")
		return
	}
	rc, err := s.docker.SaveImage(r.Context(), hostID, refs)
	if err != nil {
		writeErr(w, http.StatusBadGateway, "docker error: "+err.Error())
		return
	}
	defer rc.Close()
	s.audit(r, "image.save", strings.Join(refs, ","), "")
	w.Header().Set("Content-Type", "application/x-tar")
	w.Header().Set("Content-Disposition", `attachment; filename="images.tar"`)
	_, _ = io.Copy(w, rc)
}

// handleLoadImage loads images from an uploaded tar (docker save format).
func (s *Server) handleLoadImage(w http.ResponseWriter, r *http.Request) {
	hostID, err := s.resolveHostID(r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "no host configured")
		return
	}
	out, err := s.docker.LoadImage(r.Context(), hostID, streamingBody(w, r))
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	s.audit(r, "image.load", "", "")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "output": out})
}

// handleImportImage imports a filesystem tarball as a new image tagged ?ref=.
func (s *Server) handleImportImage(w http.ResponseWriter, r *http.Request) {
	hostID, err := s.resolveHostID(r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "no host configured")
		return
	}
	ref := r.URL.Query().Get("ref")
	if ref == "" {
		writeErr(w, http.StatusBadRequest, "ref is required")
		return
	}
	out, err := s.docker.ImportImage(r.Context(), hostID, streamingBody(w, r), ref)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	s.audit(r, "image.import", ref, "")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "output": out})
}

// spoolBuildContext stores a build's uploaded context in an unlinked temporary
// file, with the same size cap and stall timeout as other uploads.
func spoolBuildContext(w http.ResponseWriter, r *http.Request) (*os.File, error) {
	f, err := os.CreateTemp("", "dc-build-*")
	if err != nil {
		return nil, err
	}
	_ = os.Remove(f.Name()) // the descriptor keeps it; nothing is left behind
	body := http.MaxBytesReader(w, streamingBody(w, r), maxUploadBytes)
	if _, err := io.Copy(f, body); err != nil {
		f.Close()
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			return nil, errUploadTooBig
		}
		if errors.Is(err, os.ErrDeadlineExceeded) {
			return nil, errUploadStalled
		}
		return nil, err
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

// handleBuildImage builds an image from an uploaded tar context (the request
// body) and streams the daemon's build output back as newline-delimited JSON.
// Build params come from query string: tag (repeatable), dockerfile, nocache,
// and buildarg (repeatable, "KEY=VALUE").
func (s *Server) handleBuildImage(w http.ResponseWriter, r *http.Request) {
	hostID, err := s.resolveHostID(r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "no host configured")
		return
	}
	q := r.URL.Query()
	opts := docker.BuildOptions{
		Tags:       q["tag"],
		Dockerfile: q.Get("dockerfile"),
		NoCache:    q.Get("nocache") == "1",
		BuildArgs:  map[string]string{},
	}
	for _, kv := range q["buildarg"] {
		if i := strings.IndexByte(kv, '='); i > 0 {
			opts.BuildArgs[kv[:i]] = kv[i+1:]
		}
	}

	// The context is kept on disk before the build starts: the stored registry
	// credentials go to the daemon in a header ahead of the context, so the
	// Dockerfile has to be read first to send only the registries it uses.
	buildCtx, err := spoolBuildContext(w, r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	defer buildCtx.Close()
	hosts, unresolved, rerr := docker.BuildRegistries(buildCtx, opts.Dockerfile, opts.BuildArgs)
	if rerr != nil {
		opts.Warnings = append(opts.Warnings, "could not read the Dockerfile to pick registry credentials, so none were sent: "+rerr.Error())
	}
	for _, ref := range unresolved {
		opts.Warnings = append(opts.Warnings, fmt.Sprintf("could not tell which registry %q is pulled from, so no credentials were sent for it", ref))
	}
	opts.Registries = hosts
	if _, err := buildCtx.Seek(0, io.SeekStart); err != nil {
		writeErr(w, http.StatusInternalServerError, "could not read back the build context")
		return
	}

	// Stream NDJSON as the build proceeds. Flush each line so the browser sees
	// progress live rather than buffered to the end.
	w.Header().Set("Content-Type", "application/x-ndjson")
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)
	enc := json.NewEncoder(w)
	send := func(v any) {
		_ = enc.Encode(v)
		if flusher != nil {
			flusher.Flush()
		}
	}

	s.audit(r, "image.build", strings.Join(opts.Tags, ","), "")
	err = s.docker.BuildImage(r.Context(), hostID, buildCtx, opts, func(m docker.BuildMessage) { send(m) })
	if err != nil {
		send(map[string]any{"error": err.Error()})
		return
	}
	send(map[string]any{"done": true})
}

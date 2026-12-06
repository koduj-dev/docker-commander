package api

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/koduj-dev/docker-commander/internal/auth"
	"github.com/koduj-dev/docker-commander/internal/docker"
	"github.com/koduj-dev/docker-commander/internal/store"
)

// hostBody is the create payload for a Docker host.
type hostBody struct {
	Name       string `json:"name"`
	Kind       string `json:"kind"`    // local | tcp | ssh
	Address    string `json:"address"` // tcp://host:2376  |  user@host[:port]
	TLSCA      string `json:"tlsCa"`
	TLSCert    string `json:"tlsCert"`
	TLSKey     string `json:"tlsKey"`
	AlertEmail string `json:"alertEmail"`
}

func (s *Server) handleCreateHost(w http.ResponseWriter, r *http.Request) {
	var b hostBody
	if err := decodeJSON(r, &b); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid body")
		return
	}
	if b.Name == "" {
		writeErr(w, http.StatusBadRequest, "name is required")
		return
	}
	switch b.Kind {
	case "tcp":
		// The same rules as editing one: a valid address without credentials,
		// query or fragment, and TLS settings that parse and fit it.
		if err := store.ValidateTCPAddress(b.Address); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		if err := store.ValidateTLSSettings(b.Address, b.TLSCA, b.TLSCert, b.TLSKey); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
	case "ssh":
		if b.Address == "" {
			writeErr(w, http.StatusBadRequest, "address is required for tcp/ssh hosts")
			return
		}
	case "local":
		// The local host is built in (store.EnsureLocalHost). A second local
		// row would be in every caller's scope and could redirect host 0
		// (GHSA-9cp3-6qrv-wpvq), so it can't be added — by anyone.
		writeErr(w, http.StatusBadRequest, store.ErrLocalHostReserved.Error())
		return
	default:
		writeErr(w, http.StatusBadRequest, "kind must be tcp or ssh")
		return
	}

	id, err := s.store.CreateHost(r.Context(), &store.Host{
		Name: b.Name, Kind: b.Kind, Address: b.Address,
		TLSCA: b.TLSCA, TLSCert: b.TLSCert, TLSKey: b.TLSKey, AlertEmail: b.AlertEmail,
	})
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "could not create host")
		return
	}
	s.auditOn(r, id, "host.create", b.Name, b.Kind+" "+b.Address)
	writeJSON(w, http.StatusOK, map[string]int64{"id": id})
}

// scopedHostID resolves the {id} path parameter and authorizes the caller
// against that host.
//
// These routes name the host in the PATH, not in ?host=, so the permissions
// middleware authorized the `hosts` section against host 0 — which every grant
// satisfies. Without this, a role scoped to one host could rename, disable or
// delete another, and worse: /trust pins a new SSH host key, so an out-of-scope
// caller could vouch for a key the operator never saw. Host ids are sequential.
//
// Out of scope answers like missing, so the id space cannot be walked to learn
// which hosts exist.
func (s *Server) scopedHostID(w http.ResponseWriter, r *http.Request, write bool) (int64, bool) {
	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "invalid host id")
		return 0, false
	}
	// Out of reach answers like missing (see loadProject for why); visible but
	// read-only answers 403, so an operator who can see the host isn't told it
	// disappeared.
	if err := s.requireSectionOnHost(r, "hosts", false, id); err != nil {
		writeErr(w, http.StatusNotFound, "host not found")
		return 0, false
	}
	if write {
		if err := s.requireSectionOnHost(r, "hosts", true, id); err != nil {
			writeErr(w, http.StatusForbidden, "read-only")
			return 0, false
		}
		// The local host is in every scope (host 0, and its row normalises to
		// 0), so the check above passes for any Hosts writer — even one scoped
		// to a single remote host — while disabling or deleting it takes the
		// local daemon away from every user. No per-host grant can express
		// "owns the shared host", so changing it is an admin decision, like the
		// other instance-wide settings.
		if s.store.NormalizeHostID(r.Context(), id) == 0 && !s.callerIsAdmin(r) {
			writeErr(w, http.StatusForbidden, "the local host is shared by every user; only an admin can change it")
			return 0, false
		}
	}
	return id, true
}

// callerIsAdmin reports whether the signed-in caller is an admin account.
func (s *Server) callerIsAdmin(r *http.Request) bool {
	claims, ok := auth.ClaimsFrom(r.Context())
	if !ok {
		return false
	}
	u, err := s.store.UserByID(r.Context(), claims.UserID)
	return err == nil && u.IsAdmin()
}

// handleUpdateHost updates a host's per-host alert email override, its
// disabled flag and/or, for a tcp host, its connection settings (address and
// TLS CA, certificate and key). Fields are optional — only those present are
// changed — and everything is validated first and written in one transaction.
func (s *Server) handleUpdateHost(w http.ResponseWriter, r *http.Request) {
	id, ok := s.scopedHostID(w, r, true)
	if !ok {
		return
	}
	var b struct {
		AlertEmail *string `json:"alertEmail"`
		Disabled   *bool   `json:"disabled"`
		Address    *string `json:"address"`
		TLSCA      *string `json:"tlsCa"`
		TLSCert    *string `json:"tlsCert"`
		TLSKey     *string `json:"tlsKey"`
	}
	if err := decodeJSON(r, &b); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid body")
		return
	}
	upd := store.HostUpdate{AlertEmail: b.AlertEmail, Disabled: b.Disabled}
	if b.Address != nil || b.TLSCA != nil || b.TLSCert != nil || b.TLSKey != nil {
		// Admin only. Repointing a host keeps its id, so every project on it,
		// and every user's deploys there, follow the new address: a non-admin
		// could aim it at their own daemon and collect other users' deploy
		// secrets and registry credentials, or drop its TLS. Hosts write — even
		// on every host — is not enough for that.
		if !s.callerIsAdmin(r) {
			writeErr(w, http.StatusForbidden, "only an admin can change a host's connection settings")
			return
		}
		// Merged with the current row, validated and written inside the
		// store's transaction.
		upd.Connection = &store.ConnectionPatch{Address: b.Address, TLSCA: b.TLSCA, TLSCert: b.TLSCert, TLSKey: b.TLSKey}
	}
	res, err := s.store.UpdateHost(r.Context(), id, upd)
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeErr(w, http.StatusNotFound, "host not found")
		return
	case errors.Is(err, store.ErrNotTCPHost), errors.Is(err, store.ErrInvalidConnection):
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	case err != nil:
		writeErr(w, http.StatusInternalServerError, "could not update host")
		return
	}
	if upd.Connection != nil || b.Disabled != nil {
		// A cached client still points at the old address or certificates, or
		// keeps hitting a host just disabled (the monitor stops watching it on
		// its next reconcile).
		s.docker.Disconnect(id)
	}
	if upd.Connection != nil {
		s.auditOn(r, id, "host.connection", chi.URLParam(r, "id"), connectionAuditDetail(res))
	}
	if b.AlertEmail != nil {
		s.auditOn(r, hostIDParam(r), "host.update", chi.URLParam(r, "id"), *b.AlertEmail)
	}
	if b.Disabled != nil {
		action := "host.enable"
		if *b.Disabled {
			action = "host.disable"
		}
		s.auditOn(r, id, action, chi.URLParam(r, "id"), "")
	}
	// The remaining quarantine reason (empty when none) and whether this edit
	// lifted it, so an edit that did not lift is visible to the caller.
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "quarantine": res.Quarantine, "lifted": res.Lifted})
}

// connectionAuditDetail says what a connection edit changed: the old and new
// address (without any user/password an old row may hold), which TLS fields
// changed (never their values) and whether a quarantine was lifted.
func connectionAuditDetail(res store.HostUpdateResult) string {
	d := "address " + store.RedactAddress(res.Old.Address) + " -> " + store.RedactAddress(res.New.Address)
	var tls []string
	for _, f := range []struct {
		name     string
		was, now string
	}{{"ca", res.Old.TLSCA, res.New.TLSCA}, {"cert", res.Old.TLSCert, res.New.TLSCert}, {"key", res.Old.TLSKey, res.New.TLSKey}} {
		if f.was != f.now {
			tls = append(tls, f.name)
		}
	}
	if len(tls) > 0 {
		d += "; TLS changed: " + strings.Join(tls, ", ")
	} else {
		d += "; TLS unchanged"
	}
	if res.Lifted {
		d += "; quarantine lifted"
	}
	return d
}

func (s *Server) handleDeleteHost(w http.ResponseWriter, r *http.Request) {
	id, ok := s.scopedHostID(w, r, true)
	if !ok {
		return
	}
	if err := s.store.DeleteHost(r.Context(), id); err != nil {
		writeErr(w, http.StatusInternalServerError, "could not delete host")
		return
	}
	s.docker.Disconnect(id)
	s.auditOn(r, hostIDParam(r), "host.delete", chi.URLParam(r, "id"), "")
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// handleTestHost checks whether a host is reachable by fetching system info.
func (s *Server) handleTestHost(w http.ResponseWriter, r *http.Request) {
	id, ok := s.scopedHostID(w, r, false)
	if !ok {
		return
	}
	// Bound the probe so an unreachable host fails fast instead of hanging.
	ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
	defer cancel()
	info, err := s.docker.SystemInfo(ctx, id)
	if err != nil {
		// An untrusted/changed SSH host key is reported structurally so the UI
		// can show the fingerprint and offer an explicit "trust" affordance.
		var unknown *docker.HostKeyUnknownError
		if errors.As(err, &unknown) {
			writeJSON(w, http.StatusOK, map[string]any{
				"ok": false, "untrusted": true,
				"fingerprint": unknown.Fingerprint, "keyType": unknown.KeyType,
				"error": unknown.Error(),
			})
			return
		}
		var mismatch *docker.HostKeyMismatchError
		if errors.As(err, &mismatch) {
			writeJSON(w, http.StatusOK, map[string]any{
				"ok": false, "mismatch": true,
				"fingerprint": mismatch.Fingerprint,
				"error":       mismatch.Error(),
			})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "serverVersion": info.ServerVersion, "containersRunning": info.ContainersRunning})
}

// trustBody optionally carries the fingerprint the operator reviewed, so the
// server can confirm the host still presents that exact key before pinning it.
type trustBody struct {
	Fingerprint string `json:"fingerprint"`
}

// handleTrustHost pins the SSH host's current public key after explicit operator
// approval (trust-on-first-use). The key is captured server-side; if the caller
// passed the fingerprint they reviewed, it must still match — otherwise the host
// swapped keys between review and trust and we refuse.
func (s *Server) handleTrustHost(w http.ResponseWriter, r *http.Request) {
	// A write: pinning a host key is an authority decision about that host.
	id, ok := s.scopedHostID(w, r, true)
	if !ok {
		return
	}

	var b trustBody
	_ = decodeJSON(r, &b) // body is optional

	ctx, cancel := context.WithTimeout(r.Context(), 12*time.Second)
	defer cancel()

	keyLine, fingerprint, err := s.docker.ProbeHostKey(ctx, id)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	if b.Fingerprint != "" && b.Fingerprint != fingerprint {
		writeJSON(w, http.StatusOK, map[string]any{
			"ok": false, "mismatch": true, "fingerprint": fingerprint,
			"error": "host key changed since you reviewed it — not trusting",
		})
		return
	}
	if err := s.store.SetHostKey(ctx, id, keyLine); err != nil {
		writeErr(w, http.StatusInternalServerError, "could not store host key")
		return
	}
	s.docker.Disconnect(id) // force reconnect with the freshly pinned key
	s.auditOn(r, hostIDParam(r), "host.trust", chi.URLParam(r, "id"), fingerprint)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "fingerprint": fingerprint})
}

// hostIDParam is the {id} of a /hosts/{id} route: the host the action is about.
func hostIDParam(r *http.Request) int64 {
	id, _ := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	return id
}

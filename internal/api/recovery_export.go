package api

import (
	"archive/zip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"strconv"
	"time"

	"github.com/koduj-dev/docker-commander/internal/passphrase"
)

// recoveryPassphraseHeader carries the bundle passphrase out of band from the
// request body/query string — a passphrase belongs in neither: query strings
// end up in access logs and proxies, and this endpoint's body is otherwise
// plain JSON options.
const recoveryPassphraseHeader = "X-Recovery-Passphrase"

// handleExportRecoveryBundle builds and streams a portable recovery bundle.
// Body: {"includeSecrets": bool, "projectIds": [int64]?}. includeSecrets and
// the bundle's own contents are always derived server-side from this
// request's own decoded body — never trust a client-echoed flag anywhere in
// the import path, which is what would let a client turn a
// secrets-excluded export into a secrets-included one after the fact.
func (s *Server) handleExportRecoveryBundle(w http.ResponseWriter, r *http.Request) {
	var body struct {
		IncludeSecrets bool    `json:"includeSecrets"`
		ProjectIDs     []int64 `json:"projectIds"`
	}
	_ = decodeJSON(r, &body) // an empty/absent body is a valid "export everything, no secrets"
	pass := r.Header.Get(recoveryPassphraseHeader)

	manifest, err := s.buildRecoveryManifest(r.Context(), body.IncludeSecrets, body.ProjectIDs, currentUsername(r))
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}

	// A project's own files (.env, private keys, registry configs, ...) can
	// carry secrets no matter what includeSecrets says — that flag only
	// gates store-managed secrets (host/registry/SMTP/LDAP/webhook
	// credentials). Rather than guess at filtering arbitrary project files,
	// treat any bundle that carries project files as sensitive outright and
	// require it be encrypted, so an operator can never end up with an
	// unencrypted bundle they believe holds "no secrets" while it actually
	// contains a project's .env.
	if len(manifest.Projects) > 0 && pass == "" {
		writeErr(w, http.StatusBadRequest, "a passphrase is required: this export includes project files, which may contain their own secrets (e.g. .env)")
		return
	}

	// Build the zip on disk, not in a bytes.Buffer: the whole archive would
	// otherwise be held in memory just to assemble it (on top of whatever
	// SealTo needs below), and a near-maxBundleTotalBytes export can
	// otherwise transiently need well over a gigabyte of RAM.
	tmp, err := os.CreateTemp("", "dc-recovery-export-*.zip")
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer func() {
		tmp.Close()
		os.Remove(tmp.Name())
	}()

	zw := zip.NewWriter(tmp)
	mw, err := zw.Create("manifest.json")
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if err := json.NewEncoder(mw).Encode(manifest); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	budget := int64(maxBundleTotalBytes)
	for _, pm := range manifest.Projects {
		id, ok := s.projectIDBySlug(r.Context(), pm.Slug)
		if !ok {
			continue
		}
		if _, err := writeDirToZip(zw, s.projectRoot(id), "projects/"+pm.Slug+"/", &budget); err != nil {
			status := http.StatusInternalServerError
			if errors.Is(err, errBundleTooLarge) {
				status = http.StatusRequestEntityTooLarge
			}
			writeErr(w, status, "packing project "+pm.Slug+": "+err.Error())
			return
		}
	}
	if err := zw.Close(); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}

	filename := "docker-commander-recovery-" + time.Now().UTC().Format("2006-01-02") + ".dcbundle"
	w.Header().Set("Content-Disposition", `attachment; filename="`+filename+`"`)
	w.Header().Set("Content-Type", "application/octet-stream")

	var werr error
	if pass == "" {
		// No encryption requested, and (per the check above) that's only
		// reachable when the bundle carries no project files — stream
		// straight from disk to the response, no in-memory copy at all.
		werr = passphrase.WritePlainTo(w, recoveryMagic, tmp)
	} else {
		// SealTo authenticates the whole plaintext as one AEAD unit (see its
		// own doc comment — chunking would invite a truncation attack for no
		// benefit here), so this read is unavoidable, but it's now the ONLY
		// full-size in-memory copy instead of one held throughout assembly
		// plus a second one made by Seal itself.
		plain, rerr := io.ReadAll(tmp)
		if rerr != nil {
			writeErr(w, http.StatusInternalServerError, rerr.Error())
			return
		}
		werr = passphrase.SealTo(w, recoveryMagic, plain, pass)
	}
	if werr != nil {
		// Headers (and likely some body bytes) are already sent, so nothing
		// better can be done here than giving up — the client just gets a
		// truncated/corrupt download rather than a clean error response.
		return
	}

	detail := "secrets=no"
	if body.IncludeSecrets {
		detail = "secrets=yes"
	}
	s.audit(r, "recovery.export", strconv.Itoa(len(manifest.Projects)), detail)
}

// projectIDBySlug resolves a project's on-disk id from its slug, since the
// manifest (and the bundle's zip entry names) name projects by slug, not id.
func (s *Server) projectIDBySlug(ctx context.Context, slug string) (int64, bool) {
	projects, err := s.store.ListProjects(ctx)
	if err != nil {
		return 0, false
	}
	for _, p := range projects {
		if p.Slug == slug {
			return p.ID, true
		}
	}
	return 0, false
}

// buildRecoveryManifest assembles everything the bundle carries except the
// project files themselves (those are streamed straight into the zip by the
// caller, per project, to avoid holding every project's bytes twice).
func (s *Server) buildRecoveryManifest(ctx context.Context, includeSecrets bool, projectIDs []int64, exportedBy string) (*recoveryManifest, error) {
	hosts, hostNames, err := s.recoveryHosts(ctx, includeSecrets)
	if err != nil {
		return nil, err
	}
	registries, err := s.recoveryRegistries(ctx, includeSecrets)
	if err != nil {
		return nil, err
	}
	alertRules, webhooks, err := s.recoveryAlertRulesAndWebhooks(ctx, includeSecrets)
	if err != nil {
		return nil, err
	}
	settings, err := s.recoverySettings(ctx, includeSecrets)
	if err != nil {
		return nil, err
	}
	projects, err := s.recoveryProjects(ctx, includeSecrets, projectIDs, hostNames)
	if err != nil {
		return nil, err
	}

	var networks, volumes []string
	if s.docker != nil {
		if list, nerr := s.docker.ListNetworks(ctx, 0); nerr == nil {
			for _, n := range list {
				networks = append(networks, n.Name)
			}
		}
		if list, verr := s.docker.ListVolumes(ctx, 0); verr == nil {
			for _, v := range list {
				volumes = append(volumes, v.Name)
			}
		}
	}

	return &recoveryManifest{
		Version:          recoveryBundleVersion,
		ExportedAt:       time.Now().UTC().Format(time.RFC3339),
		ExportedBy:       exportedBy,
		IncludesSecrets:  includeSecrets,
		Hosts:            hosts,
		Registries:       registries,
		AlertRules:       alertRules,
		Webhooks:         webhooks,
		Settings:         settings,
		Projects:         projects,
		NetworkInventory: networks,
		VolumeInventory:  volumes,
	}, nil
}

// recoveryHosts returns every non-local host as a recoveryHost, plus a
// name-by-id map for ALL hosts (including local) so callers can resolve a
// project's HostID to a name regardless of kind.
func (s *Server) recoveryHosts(ctx context.Context, includeSecrets bool) ([]recoveryHost, map[int64]string, error) {
	hosts, err := s.store.ListHosts(ctx)
	if err != nil {
		return nil, nil, err
	}
	names := make(map[int64]string, len(hosts))
	out := make([]recoveryHost, 0, len(hosts))
	for _, h := range hosts {
		names[h.ID] = h.Name
		if h.Kind == "local" {
			// Every instance seeds its own local host (EnsureLocalHost); a
			// bundle carrying one would just collide with it on import.
			continue
		}
		rh := recoveryHost{
			Name: h.Name, Kind: h.Kind, Address: h.Address,
			TLSCA: h.TLSCA, TLSCert: h.TLSCert, HostKey: h.HostKey,
			AlertEmail: h.AlertEmail, Disabled: h.Disabled, Quarantine: h.Quarantine, QuarantineCode: h.QuarantineCode,
		}
		if includeSecrets {
			rh.TLSKey = h.TLSKey // store.ListHosts already returns this decrypted
		}
		out = append(out, rh)
	}
	return out, names, nil
}

func (s *Server) recoveryRegistries(ctx context.Context, includeSecrets bool) ([]recoveryRegistry, error) {
	regs, err := s.store.ListRegistries(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]recoveryRegistry, 0, len(regs))
	for _, reg := range regs {
		rr := recoveryRegistry{Name: reg.Name, Address: reg.Address, Username: reg.Username}
		if includeSecrets {
			if auth, err := s.store.AuthByID(ctx, reg.ID); err == nil {
				rr.Password = auth.Password
			}
		}
		out = append(out, rr)
	}
	return out, nil
}

func (s *Server) recoveryAlertRulesAndWebhooks(ctx context.Context, includeSecrets bool) ([]recoveryAlertRule, []recoveryWebhook, error) {
	rules, err := s.store.ListAlertRules(ctx)
	if err != nil {
		return nil, nil, err
	}
	hooks, err := s.store.ListWebhooks(ctx)
	if err != nil {
		return nil, nil, err
	}
	nameByID := make(map[int64]string, len(hooks))
	for _, h := range hooks {
		nameByID[h.ID] = h.Name
	}

	out := make([]recoveryAlertRule, 0, len(rules))
	for _, rule := range rules {
		cfg := rule.Config
		if cfg == "" {
			cfg = "{}"
		}
		pr := recoveryAlertRule{
			portableRule: portableRule{
				Name: rule.Name, Enabled: rule.Enabled, Type: rule.Type, Target: rule.Target,
				Config: []byte(cfg), Severity: rule.Severity, Email: rule.Email, CooldownSec: rule.CooldownSec,
			},
			Emails: rule.Emails,
		}
		if rule.WebhookID != nil {
			pr.Webhook = nameByID[*rule.WebhookID]
		}
		out = append(out, pr)
	}

	var webhooks []recoveryWebhook
	if includeSecrets {
		webhooks = make([]recoveryWebhook, 0, len(hooks))
		for _, h := range hooks {
			webhooks = append(webhooks, recoveryWebhook{
				Name: h.Name, URL: h.URL, Method: h.Method,
				Headers: h.Headers, BodyTemplate: h.BodyTemplate,
			})
		}
	}
	return out, webhooks, nil
}

func (s *Server) recoverySettings(ctx context.Context, includeSecrets bool) (recoverySettings, error) {
	disabled, err := s.store.DisabledSections(ctx)
	if err != nil {
		return recoverySettings{}, err
	}
	no2fa, err := s.store.LocalhostNo2FA(ctx)
	if err != nil {
		return recoverySettings{}, err
	}
	out := recoverySettings{DisabledSections: disabled, LocalhostNo2FA: no2fa}

	if smtp, err := s.store.GetSMTP(ctx); err == nil && smtp.Host != "" {
		rs := &recoverySMTP{Host: smtp.Host, Port: smtp.Port, Username: smtp.Username, From: smtp.From, To: smtp.To, TLS: smtp.TLS}
		if includeSecrets {
			rs.Password = smtp.Password
		}
		out.SMTP = rs
	}
	if ldap, err := s.store.GetLDAP(ctx); err == nil && ldap.URL != "" {
		rl := &recoveryLDAPConf{
			Enabled: ldap.Enabled, URL: ldap.URL, StartTLS: ldap.StartTLS, BindDN: ldap.BindDN,
			UserBaseDN: ldap.UserBaseDN, UserFilter: ldap.UserFilter, AdminGroupDN: ldap.AdminGroupDN,
		}
		if includeSecrets {
			rl.BindPassword = ldap.BindPassword
		}
		out.LDAP = rl
	}
	return out, nil
}

func (s *Server) recoveryProjects(ctx context.Context, includeSecrets bool, projectIDs []int64, hostNames map[int64]string) ([]recoveryProjectMeta, error) {
	all, err := s.store.ListProjects(ctx)
	if err != nil {
		return nil, err
	}
	var want map[int64]bool
	if len(projectIDs) > 0 {
		want = make(map[int64]bool, len(projectIDs))
		for _, id := range projectIDs {
			want[id] = true
		}
	}
	out := make([]recoveryProjectMeta, 0, len(all))
	for i := range all {
		p := all[i]
		if want != nil && !want[p.ID] {
			continue
		}
		if len(out) >= maxBundleProjects {
			break
		}
		var images []recoveryProjectImage
		for _, img := range s.captureRevisionImages(ctx, &p) {
			images = append(images, recoveryProjectImage{Service: img.Service, Image: img.Image, Digest: img.Digest})
		}
		// Secret NAMES are always exported (harmless metadata, same as a
		// webhook's name without its URL); values only when the export
		// explicitly included secrets — same gate as every other credential
		// this bundle can carry.
		var secrets []recoveryProjectSecret
		if names, serr := s.store.ListProjectSecrets(ctx, p.ID); serr == nil {
			var values map[string]string
			if includeSecrets {
				values, _ = s.store.ResolveProjectSecretEnv(ctx, p.ID)
			}
			for _, n := range names {
				secrets = append(secrets, recoveryProjectSecret{Name: n.Name, Value: values[n.Name]})
			}
		}
		var domains []recoveryDomainMapping
		if list, derr := s.store.ListDomainMappings(ctx, p.ID); derr == nil {
			for _, m := range list {
				domains = append(domains, recoveryDomainMapping{
					Domain: m.Domain, Service: m.Service, TargetPort: m.TargetPort, TLSMode: m.TLSMode,
				})
			}
		}
		out = append(out, recoveryProjectMeta{
			Slug: p.Slug, Name: p.Name, ComposeFile: p.ComposeFile,
			HostName: hostNames[p.HostID], AllowRemoteHostPaths: p.AllowRemoteHostPaths,
			LastDeployedProfiles: p.LastDeployedProfiles, Images: images, Secrets: secrets,
			DomainMappings: domains,
		})
	}
	return out, nil
}

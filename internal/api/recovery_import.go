package api

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/koduj-dev/docker-commander/internal/docker"
	"github.com/koduj-dev/docker-commander/internal/passphrase"
	"github.com/koduj-dev/docker-commander/internal/store"
)

// parseRecoveryBundle validates and decodes an uploaded bundle: the
// passphrase envelope (internal/passphrase), then the zip inside it, then
// its manifest.json. It never writes anything — both inspect and import call
// it first, and only import goes on to touch the store/filesystem.
func parseRecoveryBundle(data []byte, pass string) (*recoveryManifest, *zip.Reader, error) {
	r := bytes.NewReader(data)
	encrypted, err := passphrase.ReadFlag(r, recoveryMagic)
	if err != nil {
		return nil, nil, errors.New("not a Docker Commander recovery bundle")
	}
	var zipBytes []byte
	if encrypted {
		plain, oerr := passphrase.OpenFrom(r, recoveryMagic, pass)
		if oerr != nil {
			return nil, nil, oerr // may be passphrase.ErrPassphraseRequired
		}
		zipBytes = plain
	} else {
		rest, rerr := readAllLimit(r, maxRecoveryUploadBytes)
		if rerr != nil {
			return nil, nil, rerr
		}
		zipBytes = rest
	}

	if err := docker.CheckZip(bytes.NewReader(zipBytes), int64(len(zipBytes))); err != nil {
		if errors.Is(err, docker.ErrArchiveTooManyEntries) {
			return nil, nil, fmt.Errorf("bundle %w", err)
		}
		return nil, nil, errors.New("not a valid bundle archive")
	}
	zr, err := zip.NewReader(bytes.NewReader(zipBytes), int64(len(zipBytes)))
	if err != nil {
		return nil, nil, errors.New("not a valid bundle archive")
	}
	// Looked up in zr.File, not with zr.Open: the fs.FS side of archive/zip
	// first builds an index with a synthetic entry for every path prefix of
	// every name, which deep names in an uploaded bundle make expensive.
	var mfEntry *zip.File
	for _, f := range zr.File {
		if f.Name != "manifest.json" {
			continue
		}
		if mfEntry != nil {
			return nil, nil, errors.New("bundle has more than one manifest")
		}
		mfEntry = f
	}
	if mfEntry == nil {
		return nil, nil, errors.New("bundle has no manifest")
	}
	mf, err := mfEntry.Open()
	if err != nil {
		return nil, nil, errors.New("bundle has no manifest")
	}
	defer mf.Close()

	var manifest recoveryManifest
	// A zip entry's declared uncompressed size is untrusted (the classic zip
	// bomb: a tiny compressed entry claiming to expand to gigabytes) — cap
	// what's actually read while decoding, rather than trusting the archive's
	// own size claims.
	dec := json.NewDecoder(io.LimitReader(mf, maxManifestBytes))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&manifest); err != nil {
		return nil, nil, errors.New("invalid or unrecognised manifest")
	}
	if manifest.Version != recoveryBundleVersion {
		return nil, nil, fmt.Errorf("unsupported bundle version %d", manifest.Version)
	}
	if len(manifest.Projects) > maxBundleProjects {
		return nil, nil, fmt.Errorf("bundle carries too many projects (max %d)", maxBundleProjects)
	}
	if len(manifest.Hosts) > maxBundleCollectionItems || len(manifest.Registries) > maxBundleCollectionItems ||
		len(manifest.AlertRules) > maxBundleCollectionItems || len(manifest.Webhooks) > maxBundleCollectionItems {
		return nil, nil, fmt.Errorf("bundle carries too many hosts/registries/alert rules/webhooks (max %d each)", maxBundleCollectionItems)
	}
	return &manifest, zr, nil
}

// compatibilityReport is what handleInspectRecoveryBundle returns: what an
// import against the given target would find missing, without writing
// anything.
type compatibilityReport struct {
	MissingImages   []string `json:"missingImages"`
	MissingVolumes  []string `json:"missingVolumes"`
	UnknownHosts    []string `json:"unknownHosts"`
	SecretsExcluded bool     `json:"secretsExcluded"`
	Warnings        []string `json:"warnings"`
}

// buildCompatibilityReport checks a manifest against the target host's
// current state — every check here is read-only.
func buildCompatibilityReport(ctx context.Context, s *Server, m *recoveryManifest, hostID int64) compatibilityReport {
	rep := compatibilityReport{SecretsExcluded: !m.IncludesSecrets}

	knownHostNames := map[string]bool{}
	if hosts, err := s.store.ListHosts(ctx); err == nil {
		for _, h := range hosts {
			knownHostNames[h.Name] = true
		}
	}
	for _, h := range m.Hosts {
		knownHostNames[h.Name] = true // would exist after import
	}
	seenUnknown := map[string]bool{}
	for _, p := range m.Projects {
		if p.HostName != "" && !knownHostNames[p.HostName] && !seenUnknown[p.HostName] {
			seenUnknown[p.HostName] = true
			rep.UnknownHosts = append(rep.UnknownHosts, p.HostName)
		}
	}

	// Keyed by normalized "host/repo" (docker.ImageRepoKey — the same
	// repository parsing RunningImageDigest/imagesDiffer use), not raw
	// strings: Docker's own RepoDigests are always tagless ("alpine@sha256:…",
	// confirmed against a live daemon), so comparing a tag-preserving
	// "alpine:latest@sha256:…" against them would never match even for an
	// image that IS present.
	localTags := map[string]bool{}
	localDigests := map[string]bool{}
	if images, err := s.docker.ListImages(ctx, hostID); err == nil {
		for _, img := range images {
			for _, t := range img.RepoTags {
				localTags[docker.ImageRepoKey(t)] = true
			}
			for _, d := range img.RepoDigests {
				if i := strings.IndexByte(d, '@'); i >= 0 {
					localDigests[docker.ImageRepoKey(d[:i])+"@"+d[i+1:]] = true
				}
			}
		}
	}
	seenMissingImage := map[string]bool{}
	for _, p := range m.Projects {
		for _, img := range p.Images {
			if img.Image == "" || imageIsPresent(img, localTags, localDigests) {
				continue
			}
			display := imageDisplayRef(img)
			if seenMissingImage[display] {
				continue
			}
			seenMissingImage[display] = true
			rep.MissingImages = append(rep.MissingImages, display)
		}
	}

	localVolumes := map[string]bool{}
	if volumes, err := s.docker.ListVolumes(ctx, hostID); err == nil {
		for _, v := range volumes {
			localVolumes[v.Name] = true
		}
	}
	for _, name := range m.VolumeInventory {
		if !localVolumes[name] {
			rep.MissingVolumes = append(rep.MissingVolumes, name)
		}
	}

	if rep.SecretsExcluded && (len(m.Registries) > 0 || len(m.Hosts) > 0) {
		rep.Warnings = append(rep.Warnings, "this bundle excludes secrets — registry passwords and host TLS keys will need to be re-entered after restore")
	}
	return rep
}

// imageIsPresent reports whether img is already present locally, comparing
// by normalized repository identity (docker.ImageRepoKey) plus digest —
// never by raw reference string, since Docker's own RepoDigests never carry
// a tag ("alpine@sha256:…") even when the captured reference did
// ("alpine:latest"). localTags/localDigests are pre-normalized the same way
// by buildCompatibilityReport.
func imageIsPresent(img recoveryProjectImage, localTags, localDigests map[string]bool) bool {
	repoKey := docker.ImageRepoKey(img.Image)
	if img.Digest != "" {
		return localDigests[repoKey+"@"+img.Digest]
	}
	return localTags[repoKey]
}

// imageDisplayRef is what a missing image is reported as: the normalized
// repo@digest when a digest was captured (matching what an operator would
// actually look for with `docker images`), otherwise the raw reference.
func imageDisplayRef(img recoveryProjectImage) string {
	if img.Digest == "" {
		return img.Image
	}
	return docker.ImageRepoKey(img.Image) + "@" + img.Digest
}

// handleInspectRecoveryBundle uploads a bundle and reports its compatibility
// with the target host, without writing anything. Body: the raw bundle
// bytes; passphrase via the same header as export.
func (s *Server) handleInspectRecoveryBundle(w http.ResponseWriter, r *http.Request) {
	hostID, err := hostParam(r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "invalid host")
		return
	}
	if err := s.validateHostID(r.Context(), hostID); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	data, err := readAllLimit(streamingBody(w, r), maxRecoveryUploadBytes)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "could not read upload")
		return
	}
	manifest, _, err := parseRecoveryBundle(data, r.Header.Get(recoveryPassphraseHeader))
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	rep := buildCompatibilityReport(r.Context(), s, manifest, hostID)
	s.audit(r, "recovery.inspect", strconv.Itoa(len(manifest.Projects)), "")
	writeJSON(w, http.StatusOK, map[string]any{
		"manifest": map[string]any{
			"version":         manifest.Version,
			"exportedAt":      manifest.ExportedAt,
			"exportedBy":      manifest.ExportedBy,
			"includesSecrets": manifest.IncludesSecrets,
			"hosts":           len(manifest.Hosts),
			"registries":      len(manifest.Registries),
			"alertRules":      len(manifest.AlertRules),
			"projects":        len(manifest.Projects),
		},
		"compatibility": rep,
	})
}

// importSummary reports what handleImportRecoveryBundle actually did.
type importSummary struct {
	HostsCreated      int `json:"hostsCreated"`
	RegistriesCreated int `json:"registriesCreated"`
	WebhooksCreated   int `json:"webhooksCreated"`
	AlertRulesCreated int `json:"alertRulesCreated"`
	ProjectsCreated   int `json:"projectsCreated"`
}

// handleImportRecoveryBundle applies a bundle: hosts/registries/webhooks/
// alert rules/projects are created new or skipped by name/slug collision —
// never overwritten (the same rule alert_portability.go already applies to
// its own, narrower import). Instance-wide settings are only applied when
// applySettings=true is explicitly passed; the default is to leave a live
// instance's settings alone even if the bundle carries them.
func (s *Server) handleImportRecoveryBundle(w http.ResponseWriter, r *http.Request) {
	hostID, err := hostParam(r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "invalid host")
		return
	}
	if err := s.validateHostID(r.Context(), hostID); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	applySettings := strings.EqualFold(r.URL.Query().Get("applySettings"), "true")

	data, err := readAllLimit(streamingBody(w, r), maxRecoveryUploadBytes)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "could not read upload")
		return
	}
	manifest, zr, err := parseRecoveryBundle(data, r.Header.Get(recoveryPassphraseHeader))
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}

	summary, warnings, err := s.applyRecoveryBundle(r.Context(), manifest, zr, hostID, applySettings, currentUsername(r))
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.audit(r, "recovery.import", strconv.Itoa(summary.ProjectsCreated), fmt.Sprintf("hosts=%d registries=%d rules=%d", summary.HostsCreated, summary.RegistriesCreated, summary.AlertRulesCreated))
	writeJSON(w, http.StatusOK, map[string]any{"summary": summary, "warnings": warnings})
}

// validateBundleProjectFilesBudget sums the declared size and count of every
// "projects/" entry in the archive and rejects the whole import up front if
// either exceeds what any real export of this app could ever have produced
// (maxBundleTotalBytes / maxBundleTotalFiles) — before a single host,
// registry, or project file is written. A zip entry's declared size is
// itself untrusted, so this is a fast first gate, not the only one:
// extraction below re-enforces the same budgets against actual bytes read.
func validateBundleProjectFilesBudget(zr *zip.Reader) error {
	return validateProjectFilesBudget(zr, maxBundleTotalBytes, maxBundleTotalFiles)
}

// validateProjectFilesBudget is validateBundleProjectFilesBudget with
// injectable limits, so tests can exercise the rejection path with a
// small, cheaply-constructed archive instead of one actually sized past the
// real (gigabyte-scale) production constants.
func validateProjectFilesBudget(zr *zip.Reader, maxBytes int64, maxFiles int) error {
	var totalBytes int64
	var totalFiles int
	for _, f := range zr.File {
		if f.FileInfo().IsDir() || !strings.HasPrefix(f.Name, "projects/") {
			continue
		}
		totalFiles++
		totalBytes += int64(f.UncompressedSize64)
	}
	if totalFiles > maxFiles {
		return fmt.Errorf("bundle carries too many project files (%d, max %d)", totalFiles, maxFiles)
	}
	if totalBytes > maxBytes {
		return fmt.Errorf("bundle's project files exceed the total size limit (%d bytes, max %d)", totalBytes, maxBytes)
	}
	return nil
}

func (s *Server) applyRecoveryBundle(ctx context.Context, m *recoveryManifest, zr *zip.Reader, defaultHostID int64, applySettings bool, createdBy string) (importSummary, []string, error) {
	var summary importSummary
	var warnings []string

	if err := validateBundleProjectFilesBudget(zr); err != nil {
		return summary, nil, err
	}

	existingHosts, err := s.store.ListHosts(ctx)
	if err != nil {
		return summary, nil, err
	}
	hostIDByName := make(map[string]int64, len(existingHosts))
	for _, h := range existingHosts {
		hostIDByName[h.Name] = h.ID
	}
	for _, rh := range m.Hosts {
		if _, exists := hostIDByName[rh.Name]; exists {
			warnings = append(warnings, fmt.Sprintf("host %q already exists, skipped", rh.Name))
			continue
		}
		if rh.Kind == "local" || rh.Kind == "" {
			// This instance has its own local host; a bundle's never replaces
			// or duplicates it (see store.CreateHost).
			warnings = append(warnings, fmt.Sprintf("local host %q not imported; this instance keeps its own local host", rh.Name))
			continue
		}
		id, err := s.store.CreateHost(ctx, &store.Host{
			Name: rh.Name, Kind: rh.Kind, Address: rh.Address,
			TLSCA: rh.TLSCA, TLSCert: rh.TLSCert, TLSKey: rh.TLSKey,
			AlertEmail: rh.AlertEmail, Disabled: rh.Disabled, Quarantine: rh.Quarantine, QuarantineCode: rh.QuarantineCode,
		})
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("host %q could not be created: %s", rh.Name, err))
			continue
		}
		if rh.HostKey != "" {
			_ = s.store.SetHostKey(ctx, id, rh.HostKey)
		}
		hostIDByName[rh.Name] = id
		summary.HostsCreated++
	}

	existingRegs, err := s.store.ListRegistries(ctx)
	if err != nil {
		return summary, warnings, err
	}
	regNames := make(map[string]bool, len(existingRegs))
	for _, reg := range existingRegs {
		regNames[reg.Name] = true
	}
	for _, rr := range m.Registries {
		if regNames[rr.Name] {
			warnings = append(warnings, fmt.Sprintf("registry %q already exists, skipped", rr.Name))
			continue
		}
		if _, err := s.store.CreateRegistry(ctx, rr.Name, rr.Address, rr.Username, rr.Password); err != nil {
			warnings = append(warnings, fmt.Sprintf("registry %q could not be created: %s", rr.Name, err))
			continue
		}
		summary.RegistriesCreated++
	}

	existingHooks, err := s.store.ListWebhooks(ctx)
	if err != nil {
		return summary, warnings, err
	}
	webhookIDByName := make(map[string]int64, len(existingHooks))
	for _, h := range existingHooks {
		webhookIDByName[h.Name] = h.ID
	}
	for _, rw := range m.Webhooks {
		if _, exists := webhookIDByName[rw.Name]; exists {
			continue // the webhook already exists; rules below link to it by name as-is
		}
		id, err := s.store.CreateWebhook(ctx, &store.Webhook{
			Name: rw.Name, URL: rw.URL, Method: rw.Method, Headers: rw.Headers, BodyTemplate: rw.BodyTemplate,
		})
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("webhook %q could not be created: %s", rw.Name, err))
			continue
		}
		webhookIDByName[rw.Name] = id
		summary.WebhooksCreated++
	}

	existingRules, err := s.store.ListAlertRules(ctx)
	if err != nil {
		return summary, warnings, err
	}
	ruleNames := make(map[string]bool, len(existingRules))
	for _, r := range existingRules {
		ruleNames[r.Name] = true
	}
	for i, pr := range m.AlertRules {
		if ruleNames[strings.TrimSpace(pr.Name)] {
			warnings = append(warnings, fmt.Sprintf("alert rule %q already exists, skipped", pr.Name))
			continue
		}
		rule, warn, err := normalizeImportedRule(pr.portableRule, webhookIDByName)
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("alert rule %d (%q) skipped: %s", i+1, pr.Name, err))
			continue
		}
		if warn != "" {
			warnings = append(warnings, warn)
		}
		rule.Emails = cleanEmails(pr.Emails)
		if _, err := s.store.CreateAlertRule(ctx, rule); err != nil {
			warnings = append(warnings, fmt.Sprintf("alert rule %d (%q) skipped: could not save", i+1, rule.Name))
			continue
		}
		ruleNames[rule.Name] = true
		summary.AlertRulesCreated++
	}

	if applySettings {
		if err := s.store.SetDisabledSections(ctx, m.Settings.DisabledSections); err != nil {
			warnings = append(warnings, "could not apply disabled sections: "+err.Error())
		}
		if err := s.store.SetLocalhostNo2FA(ctx, m.Settings.LocalhostNo2FA); err != nil {
			warnings = append(warnings, "could not apply localhost-2FA setting: "+err.Error())
		}
		if m.Settings.SMTP != nil {
			if err := s.store.SetSMTP(ctx, store.SMTPConfig{
				Host: m.Settings.SMTP.Host, Port: m.Settings.SMTP.Port, Username: m.Settings.SMTP.Username,
				Password: m.Settings.SMTP.Password, From: m.Settings.SMTP.From, To: m.Settings.SMTP.To, TLS: m.Settings.SMTP.TLS,
			}); err != nil {
				warnings = append(warnings, "could not apply SMTP settings: "+err.Error())
			}
		}
		if m.Settings.LDAP != nil {
			if err := s.store.SetLDAP(ctx, store.LDAPConfig{
				Enabled: m.Settings.LDAP.Enabled, URL: m.Settings.LDAP.URL, StartTLS: m.Settings.LDAP.StartTLS,
				BindDN: m.Settings.LDAP.BindDN, BindPassword: m.Settings.LDAP.BindPassword,
				UserBaseDN: m.Settings.LDAP.UserBaseDN, UserFilter: m.Settings.LDAP.UserFilter,
				AdminGroupDN: m.Settings.LDAP.AdminGroupDN,
			}); err != nil {
				warnings = append(warnings, "could not apply LDAP settings: "+err.Error())
			}
		}
	}

	existingProjects, err := s.store.ListProjects(ctx)
	if err != nil {
		return summary, warnings, err
	}
	projectSlugs := make(map[string]bool, len(existingProjects))
	for _, p := range existingProjects {
		projectSlugs[p.Slug] = true
	}

	// Shared across every project's extraction below (decremented cumulatively,
	// not reset per project) — a per-project cap alone still lets a
	// many-project bundle unpack far more than any real export could ever
	// have packed. validateBundleProjectFilesBudget already rejected a
	// bundle whose declared metadata exceeds this; these are the same
	// budgets re-enforced against ACTUAL bytes read, in case declared sizes
	// don't match reality.
	projectByteBudget := int64(maxBundleTotalBytes)
	projectFileBudget := maxBundleTotalFiles

	for _, pm := range m.Projects {
		if projectSlugs[pm.Slug] {
			warnings = append(warnings, fmt.Sprintf("project %q already exists, skipped", pm.Slug))
			continue
		}
		targetHostID := defaultHostID
		if pm.HostName != "" {
			id, ok := hostIDByName[pm.HostName]
			if !ok {
				warnings = append(warnings, fmt.Sprintf("project %q: host %q not found, imported against the chosen target host instead", pm.Slug, pm.HostName))
			} else {
				targetHostID = id
			}
		}

		// Stage the extraction under DataDir/projects itself (not the system
		// temp dir) so the final os.Rename below is guaranteed to be on the
		// same filesystem — a cross-device rename fails outright rather than
		// silently falling back to a second, separately-checked copy. This
		// also means there is only ONE extraction into a directory that ever
		// becomes live: either the whole validated staging directory becomes
		// the project (the rename succeeds), or nothing does.
		projectsDir := filepath.Join(s.cfg.DataDir, "projects")
		if err := os.MkdirAll(projectsDir, projectDirMode); err != nil {
			warnings = append(warnings, fmt.Sprintf("project %q skipped: %s", pm.Slug, err))
			continue
		}
		staging, terr := os.MkdirTemp(projectsDir, "recovery-staging-*")
		if terr != nil {
			warnings = append(warnings, fmt.Sprintf("project %q skipped: %s", pm.Slug, terr))
			continue
		}
		if _, eerr := extractZipPrefixToDir(zr, "projects/"+pm.Slug+"/", staging, &projectByteBudget, &projectFileBudget); eerr != nil {
			warnings = append(warnings, fmt.Sprintf("project %q skipped: could not extract its files: %s", pm.Slug, eerr))
			os.RemoveAll(staging)
			if errors.Is(eerr, errBundleTooLarge) {
				// The bundle already unpacked more than any real export
				// could ever have packed — declared metadata lied. Stop
				// processing further projects rather than keep extracting
				// against an archive that's no longer trustworthy.
				break
			}
			continue
		}
		// Validate with a stand-in for each secret this project references —
		// never the real value pre-restore, but ANY non-empty value, so a
		// compose file requiring one (${NAME:?required}) doesn't get rejected
		// outright just because secrets weren't restored yet (they're created
		// below, after CreateProject gives us a project id to attach them
		// to). A value the bundle actually carried is masked normally; one it
		// didn't (secrets excluded from this export) still gets a non-empty
		// placeholder purely so validation reflects the compose file's own
		// correctness, not the unrelated fact that a secret is missing.
		var validateEnv []string
		for _, sec := range pm.Secrets {
			placeholder := "secret:unavailable"
			if sec.Value != "" {
				placeholder = s.store.MaskSecretValue(sec.Value)
			}
			validateEnv = append(validateEnv, sec.Name+"="+placeholder)
		}
		if _, verr := docker.ComposeConfigEnv(ctx, staging, pm.Slug, validateEnv); verr != nil {
			warnings = append(warnings, fmt.Sprintf("project %q skipped: its files no longer validate: %s", pm.Slug, verr))
			os.RemoveAll(staging)
			continue
		}
		// The services a domain mapping may name, resolved with the same
		// stand-ins. Not with the project's restored secrets, as the API does:
		// a secret the export left out is never restored, so a compose file
		// requiring it wouldn't resolve, and an unverified mapping would get in.
		var importServices []docker.ServiceSpec
		var servicesErr error
		if len(pm.DomainMappings) > 0 {
			importServices, servicesErr = composeServicesIn(ctx, staging, pm.Slug, validateEnv)
		}

		id, cerr := s.store.CreateProject(ctx, &store.Project{
			Name: pm.Name, Slug: pm.Slug, ComposeFile: pm.ComposeFile, HostID: targetHostID,
			AllowRemoteHostPaths: pm.AllowRemoteHostPaths, CreatedBy: createdBy,
		})
		if errors.Is(cerr, store.ErrDuplicate) {
			warnings = append(warnings, fmt.Sprintf("project %q already exists, skipped", pm.Slug))
			os.RemoveAll(staging)
			continue
		}
		if cerr != nil {
			warnings = append(warnings, fmt.Sprintf("project %q could not be created: %s", pm.Slug, cerr))
			os.RemoveAll(staging)
			continue
		}
		root := s.projectRoot(id)
		if err := os.Rename(staging, root); err != nil {
			warnings = append(warnings, fmt.Sprintf("project %q: could not finalize its files, nothing was restored: %s", pm.Slug, err))
			os.RemoveAll(staging)
			_ = s.store.DeleteProject(ctx, id)
			continue
		}
		// Restore only the secrets this bundle actually carried a value for —
		// a name exported without a value (secrets excluded from this export)
		// is not recreated with an empty/fake value, since that would let the
		// project's compose file silently resolve ${NAME} to nothing instead
		// of telling the operator it still needs restoring.
		for _, sec := range pm.Secrets {
			if sec.Value == "" {
				warnings = append(warnings, fmt.Sprintf("project %q: secret %q was not included in this export (secrets excluded) — add it before deploying", pm.Slug, sec.Name))
				continue
			}
			if _, serr := s.store.CreateProjectSecret(ctx, id, sec.Name, sec.Value, createdBy); serr != nil {
				warnings = append(warnings, fmt.Sprintf("project %q: could not restore secret %q: %s", pm.Slug, sec.Name, serr))
			}
		}
		// Restore domain mappings. A domain already claimed by something on
		// the destination (another project, or this bundle importing twice) is
		// a real conflict, not something to silently drop — same "skip with a
		// warning" treatment collisions get everywhere else in this import.
		for _, dm := range pm.DomainMappings {
			// A bundle is not the API, but it gets the API's checks: a valid
			// hostname, never the admin's own domain (the proxy would hijack it),
			// a real service, a port in range, tlsMode "acme". They used to be
			// skipped here, apart from tlsMode.
			b := domainMappingBody{
				Domain: strings.ToLower(strings.TrimSpace(dm.Domain)), Service: dm.Service,
				TargetPort: dm.TargetPort, TLSMode: dm.TLSMode,
			}
			msg, ok := s.checkDomainMappingFields(b)
			if ok {
				// Strict, unlike the API: the import has just resolved the
				// compose file, so a failure here is not a missing CLI.
				if servicesErr != nil {
					msg, ok = "could not check its service: "+servicesErr.Error(), false
				} else {
					msg, ok = mappedServiceExists(b, importServices)
				}
			}
			if !ok {
				warnings = append(warnings, fmt.Sprintf("project %q: domain %q skipped: %s", pm.Slug, dm.Domain, msg))
				continue
			}
			_, derr := s.store.CreateDomainMapping(ctx, id, b.Domain, b.Service, b.TargetPort, b.TLSMode, createdBy)
			if errors.Is(derr, store.ErrDuplicate) {
				warnings = append(warnings, fmt.Sprintf("project %q: domain %q is already mapped on this instance, skipped", pm.Slug, dm.Domain))
				continue
			}
			if derr != nil {
				warnings = append(warnings, fmt.Sprintf("project %q: could not restore domain %q: %s", pm.Slug, dm.Domain, derr))
			}
		}
		summary.ProjectsCreated++
	}

	return summary, warnings, nil
}

// extractZipPrefixToDir is extractZipToDir, scoped to entries under prefix
// within a shared multi-project zip — the same per-file safety
// (safeJoin, size cap, file-count cap) as its single-project counterpart.
//
// byteBudget and fileBudget are shared across every project extracted from
// the same bundle (the caller decrements them across calls, not just within
// one) — a per-project cap alone still lets a bundle with many projects
// unpack far more than any single export could ever have packed. Once
// either is exhausted, extraction stops and errBundleTooLarge is returned;
// the caller decides whether to abort the whole import (it should — the
// bundle already unpacked more than maxBundleTotalBytes/maxBundleTotalFiles
// alone. Any read/write error is also returned rather than swallowed, so a
// truncated or corrupted entry fails this project's extraction instead of
// silently landing a partial file.
func extractZipPrefixToDir(zr *zip.Reader, prefix, root string, byteBudget *int64, fileBudget *int) (int, error) {
	if err := os.MkdirAll(root, projectDirMode); err != nil {
		return 0, err
	}
	rt, err := os.OpenRoot(root)
	if err != nil {
		return 0, err
	}
	defer rt.Close()
	count := 0
	for _, f := range zr.File {
		if f.FileInfo().IsDir() || count >= maxProjectFiles {
			continue
		}
		rel, ok := strings.CutPrefix(f.Name, prefix)
		if !ok {
			continue
		}
		full, err := safeJoin(root, rel)
		if err != nil || f.UncompressedSize64 > maxProjectFileBytes {
			continue
		}
		if *fileBudget <= 0 || *byteBudget <= 0 {
			return count, errBundleTooLarge
		}
		rc, err := f.Open()
		if err != nil {
			return count, fmt.Errorf("reading %q: %w", f.Name, err)
		}
		content, rerr := io.ReadAll(io.LimitReader(rc, maxProjectFileBytes+1))
		rc.Close()
		if rerr != nil {
			return count, fmt.Errorf("reading %q: %w", f.Name, rerr)
		}
		if int64(len(content)) > maxProjectFileBytes {
			return count, fmt.Errorf("entry %q exceeds the per-file size limit", f.Name)
		}
		if int64(len(content)) > *byteBudget {
			return count, errBundleTooLarge
		}
		relPath, err := rootRel(root, full)
		if err != nil {
			return count, err
		}
		if err := writeRootFile(rt, relPath, content, projectDirMode, projectFileMode); err != nil {
			return count, err
		}
		*byteBudget -= int64(len(content))
		*fileBudget--
		count++
	}
	return count, nil
}

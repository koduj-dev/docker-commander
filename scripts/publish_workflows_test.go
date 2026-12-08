package scripts

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// block returns the lines nested under the YAML mapping key path (each key one
// indentation level deeper), so an assertion is about one job or one setting
// rather than anywhere in the file. Fails the test when the path is missing.
func block(t *testing.T, file string, path ...string) string {
	t.Helper()
	b, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(string(b), "\n")
	indent := func(l string) int { return len(l) - len(strings.TrimLeft(l, " ")) }
	start, end, depth, top := 0, len(lines), -1, 0
	for _, key := range path {
		found := false
		for i := start; i < end; i++ {
			l := lines[i]
			if strings.TrimSpace(l) == "" || strings.HasPrefix(strings.TrimSpace(l), "#") {
				continue
			}
			if indent(l) <= depth {
				break
			}
			if strings.HasPrefix(strings.TrimSpace(l), key+":") && (depth < 0 || indent(l) > depth) {
				depth = indent(l)
				top, start = i, i+1
				// The block ends at the next line at the same or lower indentation.
				end = len(lines)
				for j := i + 1; j < len(lines); j++ {
					s := strings.TrimSpace(lines[j])
					if s != "" && !strings.HasPrefix(s, "#") && indent(lines[j]) <= depth {
						end = j
						break
					}
				}
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("%s: no %s", file, strings.Join(path, "."))
		}
	}
	return strings.Join(lines[top:end], "\n")
}

// runScript returns the shell script of a step's `run: |` inside blk, dedented.
func runScript(t *testing.T, blk string) string {
	t.Helper()
	lines := strings.Split(blk, "\n")
	for i, l := range lines {
		if strings.TrimSpace(l) != "run: |" {
			continue
		}
		var body []string
		base := -1
		for _, b := range lines[i+1:] {
			if strings.TrimSpace(b) == "" {
				body = append(body, "")
				continue
			}
			ind := len(b) - len(strings.TrimLeft(b, " "))
			if base < 0 {
				base = ind
			}
			if ind < base {
				break
			}
			body = append(body, b[base:])
		}
		return strings.Join(body, "\n")
	}
	t.Fatal("no `run: |` step in block")
	return ""
}

// hasLine reports whether blk has a line that is exactly want, indentation
// aside — so "group: image-tags" doesn't match "group: image-tags-${{ … }}".
func hasLine(blk, want string) bool {
	for _, l := range strings.Split(blk, "\n") {
		if strings.TrimSpace(l) == want {
			return true
		}
	}
	return false
}

const (
	releaseWF = "../.github/workflows/release.yml"
	publishWF = "../.github/workflows/publish.yml"
)

// GitHub keeps ONE waiting run per concurrency group and cancels the older one.
// A group shared by every tag would drop a whole release build when three tags
// land close together, so the Release workflow's group is per tag.
func TestReleaseConcurrencyIsPerTag(t *testing.T) {
	c := block(t, releaseWF, "concurrency")
	if !hasLine(c, "group: release-${{ github.ref_name }}") {
		t.Fatalf("release.yml concurrency must be per tag:\n%s", c)
	}
	if !strings.Contains(c, "cancel-in-progress: false") {
		t.Fatalf("release.yml must not cancel an in-flight release:\n%s", c)
	}
}

// release.yml runs from the tagged commit and side by side with other tags, so
// it must not write single-version state: no tap push, no latest or X.Y tag.
func TestReleaseWorkflowPublishesOnlyItsOwnVersion(t *testing.T) {
	b, err := os.ReadFile(releaseWF)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "homebrew-tap") || strings.Contains(string(b), "HOMEBREW_TAP_TOKEN") {
		t.Error("release.yml must leave the Homebrew tap to publish.yml")
	}
	meta := block(t, releaseWF, "jobs", "image")
	if !strings.Contains(meta, "latest=false") {
		t.Error("the image job must not set latest (metadata-action's latest=auto moves it to any stable tag)")
	}
	if strings.Contains(meta, "{{major}}.{{minor}}") {
		t.Error("the image job must not push the X.Y tag")
	}
}

// publish.yml runs from main for every tag (workflow_run), each job serialized
// in its own group, and with no success gate: a gated-off run would still take
// the group's waiting slot and drop the run that should publish.
func TestPublishWorkflowShape(t *testing.T) {
	on := block(t, publishWF, "on")
	if !strings.Contains(on, `workflows: ["Release"]`) {
		t.Error("publish.yml must run after every Release run")
	}
	for job, group := range map[string]string{
		"apt":        "group: apt-${{ inputs.tag || 'newest' }}",
		"homebrew":   "group: homebrew-tap",
		"image-tags": "group: image-tags",
	} {
		if !hasLine(block(t, publishWF, "jobs", job, "concurrency"), group) {
			t.Errorf("job %s: want concurrency %q", job, group)
		}
	}
	b, _ := os.ReadFile(publishWF)
	if strings.Contains(string(b), "conclusion") {
		t.Error("publish.yml must not gate on the Release run's conclusion")
	}
	if strings.Contains(block(t, publishWF, "jobs", "homebrew"), "github.ref_name") {
		t.Error("the homebrew job must publish the newest release, not a run's tag")
	}
	hb := runScript(t, block(t, publishWF, "jobs", "homebrew"))
	if !strings.Contains(hb, `VERSION="$(./scripts/newest-release.sh)"`) {
		t.Error("the homebrew job must publish the newest release")
	}
	// The formula template must come from the published version, not main.
	if !strings.Contains(hb, `git show "${VERSION}:deploy/homebrew/dockercmd.rb.tmpl"`) || strings.Contains(hb, "deploy/homebrew/dockercmd.rb.tmpl >") {
		t.Error("the homebrew job must render the template of the version it publishes")
	}
	if !strings.Contains(runScript(t, block(t, publishWF, "jobs", "apt")), `TAG="$(./scripts/newest-release.sh)"`) {
		t.Error("an automatic APT run must publish the newest release")
	}
}

// fakeRegistry installs a docker whose `buildx imagetools` reads and writes tag
// → digest files under the returned dir.
func fakeRegistry(t *testing.T, bin string, tags map[string]string) string {
	t.Helper()
	reg := t.TempDir()
	for tag, d := range tags {
		if err := os.WriteFile(filepath.Join(reg, tag), []byte(d), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	script := `#!/bin/sh
reg='` + reg + `'
[ "$1 $2" = "buildx imagetools" ] || { echo "fake docker: $*" >&2; exit 1; }
case "$3" in
  inspect)
    ref=$6; tag=${ref##*:}
    [ "$4 $5" = "--format {{json .Manifest}}" ] || { echo "fake docker: format $4 $5" >&2; exit 1; }
    [ -n "$FAKE_INSPECT_FAIL" ] && { echo "ERROR: unexpected status from HEAD request: 503 Service Unavailable" >&2; exit 1; }
    [ -f "$reg/$tag" ] || { echo "ERROR: $ref: not found" >&2; exit 1; }
    printf '{"mediaType":"application/vnd.oci.image.index.v1+json","digest":"%s"}\n' "$(cat "$reg/$tag")" ;;
  create)
    [ -n "$FAKE_CREATE_FAIL" ] && { echo "ERROR: failed to push: 502 Bad Gateway" >&2; exit 1; }
    [ "$4" = "-t" ] || exit 1
    tag=${5##*:}; digest=${6##*@}
    grep -qx "$digest" "$reg"/* || { echo "fake docker: no source $6" >&2; exit 1; }
    printf '%s' "$digest" > "$reg/$tag"
    echo "$tag" >> "$reg/.created" ;;
  *) exit 1 ;;
esac
`
	if err := os.WriteFile(filepath.Join(bin, "docker"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	// Every digest starts out signed by the Release workflow; unsign removes one.
	var signed []string
	for _, d := range tags {
		signed = append(signed, d)
	}
	if err := os.WriteFile(filepath.Join(reg, ".signed"), []byte(strings.Join(signed, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cosign := `#!/bin/sh
reg='` + reg + `'
[ "$1" = "verify" ] || { echo "fake cosign: $*" >&2; exit 1; }
want='--certificate-identity-regexp ^https://github\.com/koduj-dev/docker-commander/\.github/workflows/release\.yml@refs/tags/v --certificate-oidc-issuer https://token.actions.githubusercontent.com'
[ "$3 $4 $5 $6" = "$want" ] || { echo "fake cosign: wrong identity: $3 $4 $5 $6" >&2; exit 1; }
[ -n "$FAKE_COSIGN_FAIL" ] && { echo "Error: getting Rekor public keys: 503" >&2; exit 1; }
digest=${2##*@}
grep -qx "$digest" "$reg/.signed" || { echo "Error: no signatures found" >&2; exit 1; }
`
	if err := os.WriteFile(filepath.Join(bin, "cosign"), []byte(cosign), 0o700); err != nil {
		t.Fatal(err)
	}
	return reg
}

// unsign marks a digest as not (yet) signed in a fake registry.
func unsign(t *testing.T, reg, digest string) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(reg, ".signed"))
	if err != nil {
		t.Fatal(err)
	}
	var keep []string
	for _, l := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		if l != digest {
			keep = append(keep, l)
		}
	}
	if err := os.WriteFile(filepath.Join(reg, ".signed"), []byte(strings.Join(keep, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

// The image-tags step itself, run against a fake gh and registry: latest and
// each X.Y end on the newest release, whatever ran last, and a version whose
// image isn't pushed yet leaves its alias alone instead of failing.
func TestImageTagsStepMovesAliasesToTheNewest(t *testing.T) {
	step := runScript(t, block(t, publishWF, "jobs", "image-tags"))
	bin := fakeGH(t, "v1.6.10\nv1.7.8\nv1.7.9\nv1.8.0\n", false)
	reg := fakeRegistry(t, bin, map[string]string{
		"1.6.10": "sha256:a610",
		"1.7.8":  "sha256:a178",
		"1.7.9":  "sha256:a179",
		// 1.8.0 released, image still pushing.
		"latest": "sha256:a610", // a backport's old release.yml moved it
		"1.7":    "sha256:a178",
		"1.6":    "sha256:a610",
	})
	cmd := exec.Command("bash", "-c", step)
	cmd.Dir = ".."
	cmd.Env = scriptEnv(bin)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("image-tags step: %v\n%s", err, out)
	}
	want := map[string]string{"1.7": "sha256:a179", "1.6": "sha256:a610", "latest": "sha256:a610"}
	for tag, d := range want {
		got, _ := os.ReadFile(filepath.Join(reg, tag))
		if string(got) != d {
			t.Errorf("%s -> %s, want %s\n%s", tag, got, d, out)
		}
	}
	if !strings.Contains(string(out), "::warning::no image") {
		t.Errorf("a missing newest image must warn:\n%s", out)
	}
	if _, err := os.Stat(filepath.Join(reg, "1.8")); err == nil {
		t.Error("1.8 must not be created before its image exists")
	}
	created, _ := os.ReadFile(filepath.Join(reg, ".created"))
	if strings.TrimSpace(string(created)) != "1.7" {
		t.Errorf("retagged %q, want only 1.7 (1.6 was already right)", created)
	}

	// Once 1.8.0's image exists, a later run puts latest and 1.8 on it.
	if err := os.WriteFile(filepath.Join(reg, "1.8.0"), []byte("sha256:a180"), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(filepath.Join(reg, ".signed"), os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("sha256:a180\n"); err != nil {
		t.Fatal(err)
	}
	f.Close()
	cmd = exec.Command("bash", "-c", step)
	cmd.Dir = ".."
	cmd.Env = scriptEnv(bin)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("second run: %v\n%s", err, out)
	}
	for tag, d := range map[string]string{"latest": "sha256:a180", "1.8": "sha256:a180"} {
		got, _ := os.ReadFile(filepath.Join(reg, tag))
		if string(got) != d {
			t.Errorf("after the image appeared: %s -> %s, want %s", tag, got, d)
		}
	}
}

// A gh failure must fail the step, not leave the aliases silently stale.
func TestImageTagsStepFailsWhenGHFails(t *testing.T) {
	step := runScript(t, block(t, publishWF, "jobs", "image-tags"))
	bin := fakeGH(t, "v1.7.9\n", true)
	fakeRegistry(t, bin, map[string]string{"1.7.9": "sha256:a179"})
	cmd := exec.Command("bash", "-c", step)
	cmd.Dir = ".."
	cmd.Env = scriptEnv(bin)
	if out, err := cmd.CombinedOutput(); err == nil {
		t.Fatalf("image-tags step succeeded although gh failed:\n%s", out)
	}
}

func runImageTags(t *testing.T, env ...string) ([]byte, error) {
	t.Helper()
	step := runScript(t, block(t, publishWF, "jobs", "image-tags"))
	bin := fakeGH(t, "v1.7.9\n", false)
	fakeRegistry(t, bin, map[string]string{"1.7.9": "sha256:a179", "latest": "sha256:old", "1.7": "sha256:old"})
	cmd := exec.Command("bash", "-c", step)
	cmd.Dir = ".."
	cmd.Env = append(scriptEnv(bin), env...)
	return cmd.CombinedOutput()
}

// A failed retag must fail the job.
func TestImageTagsStepFailsWhenARetagFails(t *testing.T) {
	if out, err := runImageTags(t, "FAKE_CREATE_FAIL=1"); err == nil {
		t.Fatalf("image-tags step succeeded although the retag failed:\n%s", out)
	}
}

// Only "not found" means the image isn't there yet; a registry outage must fail
// the job instead of passing with a warning and stale aliases.
func TestImageTagsStepFailsOnRegistryErrors(t *testing.T) {
	out, err := runImageTags(t, "FAKE_INSPECT_FAIL=1")
	if err == nil {
		t.Fatalf("image-tags step succeeded although the registry failed:\n%s", out)
	}
	if strings.Contains(string(out), "::warning::no image") {
		t.Fatalf("a registry error was reported as a missing image:\n%s", out)
	}
}

// GitHub marks every new release "Latest", a backport included, and the update
// check reads /releases/latest. The step moves the badge to the newest release
// and leaves it alone when it's already there.
func TestLatestReleaseStep(t *testing.T) {
	step := runScript(t, block(t, publishWF, "jobs", "latest-release"))
	if !hasLine(block(t, publishWF, "jobs", "latest-release", "concurrency"), "group: latest-release") {
		t.Error("latest-release must serialize")
	}
	for _, c := range []struct{ current, wantEdited string }{
		{"v1.6.11", "v1.7.9"}, // a backport took the badge
		{"v1.7.9", ""},        // already right: no edit
	} {
		bin := fakeGH(t, "v1.6.11\nv1.7.9\n", false)
		if err := os.WriteFile(filepath.Join(bin, "latest"), []byte(c.current+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("bash", "-c", step)
		cmd.Dir = ".."
		cmd.Env = scriptEnv(bin)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("latest-release step (current %s): %v\n%s", c.current, err, out)
		}
		edited, _ := os.ReadFile(filepath.Join(bin, "edited"))
		if strings.TrimSpace(string(edited)) != c.wantEdited {
			t.Errorf("current %s: edited %q, want %q", c.current, edited, c.wantEdited)
		}
	}
}

// An image the Release workflow hasn't signed (yet, or because signing failed)
// is never promoted; a cosign failure other than "not signed" fails the job.
func TestImageTagsStepPromotesOnlySignedImages(t *testing.T) {
	step := runScript(t, block(t, publishWF, "jobs", "image-tags"))
	bin := fakeGH(t, "v1.7.8\nv1.7.9\n", false)
	reg := fakeRegistry(t, bin, map[string]string{"1.7.8": "sha256:a178", "1.7.9": "sha256:a179", "latest": "sha256:a178", "1.7": "sha256:a178"})
	unsign(t, reg, "sha256:a179")
	cmd := exec.Command("bash", "-c", step)
	cmd.Dir = ".."
	cmd.Env = scriptEnv(bin)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("image-tags step: %v\n%s", err, out)
	}
	for _, tag := range []string{"latest", "1.7"} {
		if got, _ := os.ReadFile(filepath.Join(reg, tag)); string(got) != "sha256:a178" {
			t.Errorf("%s moved to unsigned %s\n%s", tag, got, out)
		}
	}
	if !strings.Contains(string(out), "is not signed") {
		t.Errorf("an unsigned image must warn:\n%s", out)
	}

	if out, err := runImageTags(t, "FAKE_COSIGN_FAIL=1"); err == nil {
		t.Fatalf("image-tags step succeeded although cosign failed:\n%s", out)
	}
}

// A release GitHub marks as pre-release is not "the newest release", even with
// a plain vX.Y.Z tag: the script asks gh to leave pre-releases out.
func TestNewestReleaseExcludesGitHubPreReleases(t *testing.T) {
	bin := fakeGH(t, "v1.7.9\n", false)
	cmd := exec.Command("bash", "newest-release.sh")
	cmd.Env = scriptEnv(bin)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("newest-release: %v\n%s", err, out)
	}
	args, _ := os.ReadFile(filepath.Join(bin, "gh.args"))
	if !strings.Contains(string(args), "--exclude-pre-releases") {
		t.Fatalf("gh release list args %q lack --exclude-pre-releases", args)
	}
}

// The helper itself: a path that isn't there must not pass vacuously.
func TestBlockFindsNestedKeysOnly(t *testing.T) {
	if !strings.Contains(block(t, publishWF, "jobs", "homebrew", "concurrency"), "homebrew-tap") {
		t.Fatal("block did not find jobs.homebrew.concurrency")
	}
	if strings.Contains(block(t, publishWF, "jobs", "apt"), "homebrew-tap") {
		t.Fatal("block(jobs.apt) leaked into the next job")
	}
}

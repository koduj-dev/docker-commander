package scripts

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// fakeGH installs a gh that answers `release list` from releases (one tag per
// line). Like the real one, it prints JSON unless asked for the tag names with
// -q, and it can be told to fail. Returns the bin dir.
func fakeGH(t *testing.T, releases string, fail bool) string {
	t.Helper()
	bin := t.TempDir()
	rel := filepath.Join(bin, "releases")
	if err := os.WriteFile(rel, []byte(releases), 0o600); err != nil {
		t.Fatal(err)
	}
	script := `#!/bin/sh
echo "$@" >> '` + filepath.Join(bin, "gh.args") + `'
[ -n "$FAKE_GH_FAIL" ] && { echo "HTTP 403: API rate limit exceeded" >&2; exit 1; }
case "$*" in
  "release list -R koduj-dev/docker-commander --exclude-drafts --exclude-pre-releases --limit 200 --json tagName -q .[].tagName")
    cat '` + rel + `' ;;
  "release view -R koduj-dev/docker-commander --json tagName -q .tagName")
    cat '` + filepath.Join(bin, "latest") + `' ;;
  "release edit "*" -R koduj-dev/docker-commander --latest")
    set -- $*; printf '%s\n' "$3" > '` + filepath.Join(bin, "latest") + `'
    echo "$3" >> '` + filepath.Join(bin, "edited") + `' ;;
  "release list "*)
    # Unfiltered: JSON, which matches no tag pattern.
    sed 's/.*/{"tagName":"&"}/' '` + rel + `' | paste -sd, | sed 's/^/[/;s/$/]/' ;;
  *) echo "fake gh: unexpected $*" >&2; exit 1 ;;
esac
`
	if err := os.WriteFile(filepath.Join(bin, "gh"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	if fail {
		t.Setenv("FAKE_GH_FAIL", "1")
	}
	return bin
}

func scriptEnv(bin string) []string {
	return append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "GITHUB_REPOSITORY=koduj-dev/docker-commander")
}

func runNewest(t *testing.T, releases string, fail bool, args ...string) (string, int) {
	t.Helper()
	cmd := exec.Command("bash", append([]string{"newest-release.sh"}, args...)...)
	cmd.Env = scriptEnv(fakeGH(t, releases, fail))
	var stdout strings.Builder
	cmd.Stdout = &stdout
	err := cmd.Run()
	var ee *exec.ExitError
	switch {
	case err == nil:
		return strings.TrimSpace(stdout.String()), 0
	case errors.As(err, &ee):
		return strings.TrimSpace(stdout.String()), ee.ExitCode()
	default:
		t.Fatalf("run: %v", err)
		return "", -1
	}
}

const someReleases = "v1.6.8\nv1.7.4\nv1.7.3\nv1.7.10-rc.1\nnightly\nv1.7.9\nv1.6.10\n"

// The newest stable release, in version order (v1.6.10 > v1.6.8), whatever tag
// a run was started for (#396).
func TestNewestRelease(t *testing.T) {
	got, code := runNewest(t, someReleases, false)
	if code != 0 || got != "v1.7.9" {
		t.Fatalf("newest-release = %q (exit %d), want v1.7.9", got, code)
	}
}

// --lines gives the newest release of every X.Y line, for the image's X.Y tags.
func TestNewestReleaseLines(t *testing.T) {
	got, code := runNewest(t, someReleases, false, "--lines")
	want := "1.6 v1.6.10\n1.7 v1.7.9"
	if code != 0 || got != want {
		t.Fatalf("newest-release --lines = %q (exit %d), want %q", got, code, want)
	}
}

func TestNewestReleaseNoStableRelease(t *testing.T) {
	if _, code := runNewest(t, "v2.0.0-rc.1\n", false); code != 1 {
		t.Fatalf("no stable release: exit %d, want 1", code)
	}
}

// A failing gh must fail the script, not read as an empty release list.
func TestNewestReleaseFailsWhenGHFails(t *testing.T) {
	out, code := runNewest(t, someReleases, true)
	if code == 0 || out != "" {
		t.Fatalf("gh failure: exit %d, output %q; want a failure and no output", code, out)
	}
}

func TestNewestReleaseRejectsUnknownArgs(t *testing.T) {
	if _, code := runNewest(t, someReleases, false, "v1.7.9"); code != 2 {
		t.Fatalf("unknown argument: exit %d, want 2", code)
	}
}

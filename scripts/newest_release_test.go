package scripts

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// runNewest runs newest-release.sh against a fake gh that lists releases and
// returns its stdout, exit code and the arguments gh was called with.
func runNewest(t *testing.T, releases string, args ...string) (string, int, string) {
	t.Helper()
	bin := t.TempDir()
	argLog := filepath.Join(bin, "gh.args")
	if err := os.WriteFile(filepath.Join(bin, "releases"), []byte(releases), 0o600); err != nil {
		t.Fatal(err)
	}
	fake := "#!/bin/sh\necho \"$@\" > '" + argLog + "'\ncat '" + filepath.Join(bin, "releases") + "'\n"
	if err := os.WriteFile(filepath.Join(bin, "gh"), []byte(fake), 0o700); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("bash", append([]string{"newest-release.sh"}, args...)...)
	cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "GITHUB_REPOSITORY=koduj-dev/docker-commander")
	var stdout strings.Builder
	cmd.Stdout = &stdout
	err := cmd.Run()
	code := 0
	var ee *exec.ExitError
	switch {
	case err == nil:
	case errors.As(err, &ee):
		code = ee.ExitCode()
	default:
		t.Fatalf("run: %v", err)
	}
	gotArgs, _ := os.ReadFile(argLog)
	return strings.TrimSpace(stdout.String()), code, string(gotArgs)
}

// A backport tagged after a newer line must not be published over it, and a
// run must publish the newest even when it was started for an older tag (#396).
func TestNewestRelease(t *testing.T) {
	releases := "v1.6.7\nv1.7.4\nv1.7.3\nv1.7.10-rc.1\nnightly\nv1.7.9\n"
	cases := []struct {
		name string
		args []string
		want string
	}{
		{"newest among releases", nil, "v1.7.9"},
		{"the running tag is newer than every release", []string{"v1.7.10"}, "v1.7.10"},
		{"a backport run still yields the newer line", []string{"v1.6.8"}, "v1.7.9"},
		{"a pre-release argument is ignored", []string{"v1.8.0-rc.1"}, "v1.7.9"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, code, _ := runNewest(t, releases, c.args...)
			if code != 0 || got != c.want {
				t.Fatalf("newest-release %v = %q (exit %d), want %q", c.args, got, code, c.want)
			}
		})
	}
}

// Version order, not lexical order: v1.7.10 is newer than v1.7.9.
func TestNewestReleaseUsesVersionOrder(t *testing.T) {
	if got, _, _ := runNewest(t, "v1.7.10\nv1.7.9\n"); got != "v1.7.10" {
		t.Fatalf("newest of v1.7.9, v1.7.10 = %q, want v1.7.10", got)
	}
}

func TestNewestReleaseNoStableRelease(t *testing.T) {
	if _, code, _ := runNewest(t, "v2.0.0-rc.1\n"); code != 1 {
		t.Fatalf("no stable release: exit %d, want 1", code)
	}
}

// A draft has no published assets yet; listing it as the newest would make a
// job publish a release that doesn't exist.
func TestNewestReleaseSkipsDrafts(t *testing.T) {
	_, _, args := runNewest(t, "v1.7.4\n")
	if !strings.Contains(args, "--exclude-drafts") || !strings.Contains(args, "-R koduj-dev/docker-commander") {
		t.Fatalf("gh release list args = %q, want --exclude-drafts and -R", args)
	}
}

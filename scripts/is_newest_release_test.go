package scripts

import (
	"errors"
	"os"
	"os/exec"
	"strings"
	"testing"
)

// runNewest runs is-newest-release.sh with the given tag and stdin and returns
// its exit code.
func runNewest(t *testing.T, tag, tags string) int {
	t.Helper()
	cmd := exec.Command("bash", "is-newest-release.sh", tag)
	cmd.Stdin = strings.NewReader(tags)
	out, err := cmd.CombinedOutput()
	var ee *exec.ExitError
	switch {
	case err == nil:
		return 0
	case errors.As(err, &ee):
		return ee.ExitCode()
	default:
		t.Fatalf("run: %v\n%s", err, out)
		return -1
	}
}

// A backport tagged after a newer line must not be published over it (#396).
func TestIsNewestRelease(t *testing.T) {
	tags := "v1.6.6\nv1.7.4\nv1.7.3\nv1.7.10-rc.1\nnightly\n"
	cases := []struct {
		name, tag string
		want      int
	}{
		{"newest patch", "v1.7.5", 0},
		{"the current newest itself", "v1.7.4", 0},
		{"backport to an older line", "v1.6.7", 1},
		// sort -V, not a string sort: 1.7.10 is newer than 1.7.9.
		{"double-digit patch", "v1.7.10", 0},
		{"pre-release tags on stdin are ignored", "v1.7.9", 0},
		{"not a release tag", "main", 2},
		{"pre-release argument", "v1.8.0-rc.1", 2},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := runNewest(t, c.tag, tags); got != c.want {
				t.Fatalf("is-newest-release %s = %d, want %d", c.tag, got, c.want)
			}
		})
	}
}

// Version order, not lexical order: v1.7.9 is older than v1.7.10.
func TestIsNewestReleaseUsesVersionOrder(t *testing.T) {
	if got := runNewest(t, "v1.7.9", "v1.7.10\n"); got != 1 {
		t.Fatalf("v1.7.9 against v1.7.10 = %d, want 1 (older)", got)
	}
}

// The workflows must actually consult the check — a script nobody calls
// guards nothing.
func TestPublishWorkflowsUseNewestCheck(t *testing.T) {
	for _, wf := range []string{"../.github/workflows/apt-publish.yml", "../.github/workflows/release.yml"} {
		b, err := os.ReadFile(wf)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(b), "scripts/is-newest-release.sh") {
			t.Errorf("%s does not call scripts/is-newest-release.sh", wf)
		}
	}
	apt, err := os.ReadFile("../.github/workflows/apt-publish.yml")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(apt), "github.event.workflow_run.head_branch") {
		t.Error("apt-publish.yml must publish the tag that triggered the Release run, not the latest release")
	}
}

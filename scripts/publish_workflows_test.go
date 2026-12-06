package scripts

import (
	"os"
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

const (
	releaseWF = "../.github/workflows/release.yml"
	aptWF     = "../.github/workflows/apt-publish.yml"
)

// GitHub keeps ONE waiting run per concurrency group and cancels the older one.
// A group shared by every tag would drop a whole release build when three tags
// land close together, so the Release workflow's group is per tag.
func TestReleaseConcurrencyIsPerTag(t *testing.T) {
	c := block(t, releaseWF, "concurrency")
	if !strings.Contains(c, "github.ref_name") {
		t.Fatalf("release.yml concurrency must be per tag:\n%s", c)
	}
	if !strings.Contains(c, "cancel-in-progress: false") {
		t.Fatalf("release.yml must not cancel an in-flight release:\n%s", c)
	}
}

// The single-writer publishers serialize, and each publishes the newest release
// rather than its own tag, so the run left standing in a queue of one publishes
// the right version and a backport never replaces the newer line (#396).
func TestPublishersPublishTheNewestRelease(t *testing.T) {
	hb := block(t, releaseWF, "jobs", "homebrew")
	if !strings.Contains(block(t, releaseWF, "jobs", "homebrew", "concurrency"), "group: homebrew-tap") {
		t.Error("the homebrew job must serialize tap pushes in its own concurrency group")
	}
	if !strings.Contains(hb, `VERSION="$(./scripts/newest-release.sh)"`) {
		t.Error("the homebrew job must publish the newest release")
	}
	if strings.Contains(hb, "VERSION: ${{ github.ref_name }}") {
		t.Error("the homebrew job must not publish this run's own tag")
	}

	apt := block(t, aptWF, "jobs", "apt")
	if !strings.Contains(apt, `TAG="$(./scripts/newest-release.sh)"`) {
		t.Error("an automatic APT run must publish the newest release")
	}
	if !strings.Contains(block(t, aptWF, "concurrency"), "group: apt-publish") {
		t.Error("APT publishes must serialize")
	}
}

// `latest` on the image follows the newest release; latest=auto would move it
// to a backport's tag.
func TestImageLatestFollowsTheNewestRelease(t *testing.T) {
	img := block(t, releaseWF, "jobs", "image")
	if !strings.Contains(img, `./scripts/newest-release.sh "$GITHUB_REF_NAME"`) {
		t.Error("the image job must compute whether this tag is the newest release")
	}
	if !strings.Contains(img, "latest=${{ steps.newest.outputs.latest }}") {
		t.Error("the image's latest flavor must come from the newest-release check, not latest=auto")
	}
}

// The helper itself: a path that isn't there must not pass vacuously.
func TestBlockFindsNestedKeysOnly(t *testing.T) {
	if !strings.Contains(block(t, releaseWF, "jobs", "homebrew", "needs"), "release") {
		t.Fatal("block did not find jobs.homebrew.needs")
	}
	img := block(t, releaseWF, "jobs", "image")
	if strings.Contains(img, "homebrew-tap") {
		t.Fatal("block(jobs.image) leaked into the next job")
	}
}

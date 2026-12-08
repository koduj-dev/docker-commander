package scripts

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// fakeReprepro stands in for reprepro: it copies the .deb into pool/ and
// regenerates dists/stable/Packages from the whole pool, like the real index.
// When RACE_REMOTE is set it first publishes a competing package into that
// remote — once, or on every call with RACE_ALWAYS — the way context-commander
// can between our fetch and push. Its scratch clones go under RACE_TMP.
// FAIL_REPREPRO makes it fail. Every call is appended to CALL_LOG.
const fakeReprepro = `#!/usr/bin/env bash
set -euo pipefail
echo "$5" >> "$CALL_LOG"
[ -z "${FAIL_REPREPRO:-}" ] || { echo "reprepro: broken" >&2; exit 1; }
regen() { mkdir -p dists/stable; ls pool > dists/stable/Packages; }
if [ -n "${RACE_REMOTE:-}" ] && { [ -n "${RACE_ALWAYS:-}" ] || [ ! -e "$RACE_REMOTE.raced" ]; }; then
  touch "$RACE_REMOTE.raced"
  other=$(mktemp -d -p "$RACE_TMP")
  n=$(ls "$RACE_TMP" | wc -l)
  git clone -q "$RACE_REMOTE" "$other"
  ( cd "$other" && mkdir -p pool && echo other > "pool/ccd_1.0.$n.deb" && regen &&
    git add -A && git -c user.name=o -c user.email=o@x commit -qm "ccd 1.0.$n" && git push -q )
fi
mkdir -p pool
cp "$5" pool/
regen
`

type aptEnv struct {
	remote, work, deb, calls string
	env                      []string
}

// newAptEnv builds a bare "koduj-dev/apt" remote with one published package,
// a clone of it to publish from, a .deb to add, and fake reprepro/gpg on PATH.
func newAptEnv(t *testing.T) *aptEnv {
	t.Helper()
	dir := t.TempDir()
	e := &aptEnv{
		remote: filepath.Join(dir, "apt.git"),
		work:   filepath.Join(dir, "aptrepo"),
		deb:    filepath.Join(dir, "pkgs", "dockercmd_1.7.5_amd64.deb"),
		calls:  filepath.Join(dir, "calls.log"),
	}
	bin := filepath.Join(dir, "bin")
	for p, body := range map[string]string{
		filepath.Join(bin, "reprepro"): fakeReprepro,
		filepath.Join(bin, "gpg"):      "#!/bin/sh\necho PUBLIC-KEY\n",
		e.deb:                          "deb",
	} {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	e.env = append(os.Environ(),
		"PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"),
		"CALL_LOG="+e.calls, "APT_PUBLISH_DELAY=0", "RACE_TMP="+filepath.Join(dir, "race"),
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@x", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@x",
		"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")

	if err := os.Mkdir(filepath.Join(dir, "race"), 0o755); err != nil {
		t.Fatal(err)
	}
	seed := filepath.Join(dir, "seed")
	e.git(t, dir, "init", "-q", "--bare", "-b", "main", e.remote)
	e.git(t, dir, "clone", "-q", e.remote, seed)
	if err := os.MkdirAll(filepath.Join(seed, "pool"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(seed, "pool", "dockercmd_1.7.4_amd64.deb"), []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	e.git(t, seed, "add", "-A")
	e.git(t, seed, "commit", "-qm", "dockercmd 1.7.4")
	e.git(t, seed, "push", "-q", "origin", "HEAD:main")
	e.git(t, dir, "clone", "-q", e.remote, e.work)
	return e
}

func (e *aptEnv) git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = e.env
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func (e *aptEnv) publish(t *testing.T, extraEnv ...string) (string, error) {
	t.Helper()
	cmd := exec.Command("bash", "apt-publish.sh", e.work, "v1.7.5", e.deb)
	cmd.Env = append(append([]string{}, e.env...), extraEnv...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// remoteFile reads a file at the remote's main tip — what apt users get.
func (e *aptEnv) remoteFile(t *testing.T, path string) string {
	t.Helper()
	return e.git(t, e.work, "--git-dir="+e.remote, "show", "main:"+path)
}

func (e *aptEnv) reprepros(t *testing.T) int {
	t.Helper()
	b, err := os.ReadFile(e.calls)
	if err != nil {
		return 0
	}
	return strings.Count(string(b), "\n")
}

func TestAptPublish(t *testing.T) {
	e := newAptEnv(t)
	if out, err := e.publish(t); err != nil {
		t.Fatalf("publish: %v\n%s", err, out)
	}
	if got := e.remoteFile(t, "dists/stable/Packages"); got != "dockercmd_1.7.4_amd64.deb\ndockercmd_1.7.5_amd64.deb" {
		t.Errorf("index:\n%s", got)
	}
	if got := e.git(t, e.work, "--git-dir="+e.remote, "log", "-1", "--format=%s", "main"); got != "dockercmd 1.7.5" {
		t.Errorf("commit subject %q", got)
	}
	if got := e.remoteFile(t, "key.asc"); got != "PUBLIC-KEY" {
		t.Errorf("key.asc %q", got)
	}

	// Re-publishing the same tag changes nothing and still succeeds.
	head := e.git(t, e.work, "--git-dir="+e.remote, "rev-parse", "main")
	if out, err := e.publish(t); err != nil || !strings.Contains(out, "already up to date") {
		t.Fatalf("re-publish: %v\n%s", err, out)
	}
	if got := e.git(t, e.work, "--git-dir="+e.remote, "rev-parse", "main"); got != head {
		t.Error("an up-to-date re-publish pushed a commit")
	}
}

// #374: context-commander pushes between our fetch and our push. The refused
// push must be retried on top of its commit, with the index rebuilt from the
// combined pool, without dropping its package or force-pushing over it.
func TestAptPublishRetriesWhenTheOtherProjectPushedFirst(t *testing.T) {
	e := newAptEnv(t)
	out, err := e.publish(t, "RACE_REMOTE="+e.remote)
	if err != nil {
		t.Fatalf("publish: %v\n%s", err, out)
	}
	if !strings.Contains(out, "push refused (attempt 1)") {
		t.Fatalf("the race didn't refuse the first push, so the retry wasn't exercised:\n%s", out)
	}
	want := "ccd_1.0.1.deb\ndockercmd_1.7.4_amd64.deb\ndockercmd_1.7.5_amd64.deb"
	if got := e.remoteFile(t, "dists/stable/Packages"); got != want {
		t.Errorf("index doesn't cover both projects:\n%s\nwant:\n%s", got, want)
	}
	if got := e.git(t, e.work, "--git-dir="+e.remote, "log", "--format=%s", "main"); got != "dockercmd 1.7.5\nccd 1.0.1\ndockercmd 1.7.4" {
		t.Errorf("history (other project's commit must be kept, ours on top):\n%s", got)
	}
	if n := e.reprepros(t); n != 2 {
		t.Errorf("reprepro ran %d times, want 2 (once per attempt)", n)
	}
}

// The other project keeps winning the race: give up after the attempt limit.
func TestAptPublishGivesUp(t *testing.T) {
	e := newAptEnv(t)
	out, err := e.publish(t, "RACE_REMOTE="+e.remote, "RACE_ALWAYS=1", "APT_PUBLISH_ATTEMPTS=3")
	if err == nil {
		t.Fatalf("publish succeeded although every push lost the race:\n%s", out)
	}
	if !strings.Contains(out, "after 3 attempts") {
		t.Errorf("output:\n%s", out)
	}
	if n := e.reprepros(t); n != 3 {
		t.Errorf("reprepro ran %d times, want 3", n)
	}
}

// A push refused while origin didn't move (no write access, a rejecting hook)
// is not a race: fail at once with git's error instead of retrying and
// blaming the other project.
func TestAptPublishDoesNotRetryAPermanentRefusal(t *testing.T) {
	e := newAptEnv(t)
	hook := filepath.Join(e.remote, "hooks", "pre-receive")
	if err := os.WriteFile(hook, []byte("#!/bin/sh\necho 'denied by hook' >&2\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	out, err := e.publish(t)
	if err == nil {
		t.Fatalf("publish succeeded against a remote that refuses every push:\n%s", out)
	}
	if n := e.reprepros(t); n != 1 {
		t.Errorf("reprepro ran %d times, want 1", n)
	}
	if strings.Contains(out, "push refused (attempt") || !strings.Contains(out, "not a race") || !strings.Contains(out, "denied by hook") {
		t.Errorf("output:\n%s", out)
	}
}

// A reprepro failure is not a refused push: it must abort at once, not commit
// a half-built archive and not burn the retries.
func TestAptPublishAbortsOnRepreproFailure(t *testing.T) {
	e := newAptEnv(t)
	head := e.git(t, e.work, "--git-dir="+e.remote, "rev-parse", "main")
	out, err := e.publish(t, "FAIL_REPREPRO=1")
	if err == nil {
		t.Fatalf("publish succeeded although reprepro failed:\n%s", out)
	}
	if n := e.reprepros(t); n != 1 {
		t.Errorf("reprepro ran %d times, want 1", n)
	}
	if strings.Contains(out, "retrying") {
		t.Errorf("a reprepro failure was retried:\n%s", out)
	}
	if got := e.git(t, e.work, "--git-dir="+e.remote, "rev-parse", "main"); got != head {
		t.Error("a failed reprepro run pushed a commit")
	}
}

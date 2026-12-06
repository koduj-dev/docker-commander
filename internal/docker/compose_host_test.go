package docker

import (
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"

	"github.com/koduj-dev/docker-commander/internal/store"
)

func envHas(env []string, want string) bool {
	for _, e := range env {
		if e == want {
			return true
		}
	}
	return false
}

func TestComposeHostEnv_Local(t *testing.T) {
	for _, h := range []*store.Host{nil, {Kind: "local"}, {Kind: ""}} {
		env, cleanup, err := ComposeHostEnv(h)
		if err != nil || env != nil {
			t.Errorf("local host should yield nil env, got %v (err %v)", env, err)
		}
		cleanup() // must be safe
	}
}

func TestComposeHostEnv_TCPPlain(t *testing.T) {
	env, cleanup, err := ComposeHostEnv(&store.Host{Kind: "tcp", Name: "edge", Address: "tcp://10.0.0.9:2375"})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	if !envHas(env, "DOCKER_HOST=tcp://10.0.0.9:2375") {
		t.Errorf("missing DOCKER_HOST, got %v", env)
	}
	for _, e := range env {
		if strings.HasPrefix(e, "DOCKER_CERT_PATH") {
			t.Errorf("plain TCP must not set DOCKER_CERT_PATH: %v", env)
		}
	}
}

func TestComposeHostEnv_SSH(t *testing.T) {
	env, _, err := ComposeHostEnv(&store.Host{Kind: "ssh", Address: "deploy@host.lan"})
	if err != nil || !envHas(env, "DOCKER_HOST=ssh://deploy@host.lan") {
		t.Errorf("ssh env = %v (err %v)", env, err)
	}
	// An address already carrying the scheme must not be double-prefixed.
	env2, _, _ := ComposeHostEnv(&store.Host{Kind: "ssh", Address: "ssh://deploy@host.lan"})
	if !envHas(env2, "DOCKER_HOST=ssh://deploy@host.lan") {
		t.Errorf("ssh:// prefix double-applied: %v", env2)
	}
}

// PENTEST: a TCP+TLS host materialises certs to a private dir (0700) with the
// key 0600, and cleanup wipes them — the private key is never left on disk.
func TestComposeHostEnv_TCPTLS_CertsLockedAndCleaned(t *testing.T) {
	h := &store.Host{
		Kind: "tcp", Name: "secure", Address: "tcp://reg.lan:2376",
		TLSCA: "CA-PEM", TLSCert: "CERT-PEM", TLSKey: "KEY-PEM",
	}
	env, cleanup, err := ComposeHostEnv(h)
	if err != nil {
		t.Fatal(err)
	}
	if !envHas(env, "DOCKER_TLS_VERIFY=1") {
		t.Errorf("TLS host should set DOCKER_TLS_VERIFY, got %v", env)
	}
	var dir string
	for _, e := range env {
		if strings.HasPrefix(e, "DOCKER_CERT_PATH=") {
			dir = strings.TrimPrefix(e, "DOCKER_CERT_PATH=")
		}
	}
	if dir == "" {
		t.Fatal("DOCKER_CERT_PATH not set")
	}
	if fi, err := os.Stat(dir); err != nil || fi.Mode().Perm() != 0o700 {
		t.Errorf("cert dir mode = %v (err %v), want 0700", fi.Mode().Perm(), err)
	}
	if fi, err := os.Stat(dir + "/key.pem"); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("key.pem mode = %v (err %v), want 0600", fi.Mode().Perm(), err)
	}
	cleanup()
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("cert dir should be removed after cleanup, stat err = %v", err)
	}
}

func TestComposeHostEnv_TCPNoAddress(t *testing.T) {
	if _, _, err := ComposeHostEnv(&store.Host{Kind: "tcp", Name: "x"}); err == nil {
		t.Error("a TCP host with no address should error")
	}
}

// pinnedHostKey returns a fresh ed25519 public key as an authorized_keys line.
func pinnedHostKey(t *testing.T) (ssh.PublicKey, string) {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	sp, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	return sp, string(ssh.MarshalAuthorizedKey(sp))
}

// envValue returns the value of key in env ("" when absent).
func envValue(env []string, key string) string {
	for _, e := range env {
		if v, ok := strings.CutPrefix(e, key+"="); ok {
			return v
		}
	}
	return ""
}

// A compose deploy to an SSH host with a key pinned in Docker Commander must
// verify against that key, not ~/.ssh/known_hosts (#397): an ssh wrapper first
// on PATH runs the real ssh with only the pinned key as its trust store.
func TestComposeHostEnv_SSHPinnedKeyWrapper(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no sh wrapper on Windows")
	}
	// A fake "real" ssh that records its arguments.
	bin := t.TempDir()
	argsFile := filepath.Join(bin, "args")
	fake := "#!/bin/sh\nprintf '%s\\n' \"$@\" > " + shellQuote(argsFile) + "\n"
	if err := os.WriteFile(filepath.Join(bin, "ssh"), []byte(fake), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	prev := sshSupportsOption
	sshSupportsOption = func(_, opt string) bool { return opt == "KnownHostsCommand=none" }
	t.Cleanup(func() { sshSupportsOption = prev })

	key, line := pinnedHostKey(t)
	env, cleanup, err := ComposeHostEnv(&store.Host{Kind: "ssh", Name: "prod", Address: "deploy@host.lan:2222", HostKey: line})
	if err != nil {
		t.Fatal(err)
	}
	if !envHas(env, "DOCKER_HOST=ssh://deploy@host.lan:2222") {
		t.Fatalf("missing DOCKER_HOST: %v", env)
	}
	path := envValue(env, "PATH")
	if path == "" {
		t.Fatalf("pinned key must put an ssh wrapper on PATH, env = %v", env)
	}
	dir := strings.Split(path, string(os.PathListSeparator))[0]
	if fi, err := os.Stat(dir); err != nil || fi.Mode().Perm() != 0o700 {
		t.Fatalf("wrapper dir must be private 0700: %v %v", fi, err)
	}

	// Resolve `ssh` from the child's PATH, the way the docker CLI process does
	// (exec.Command would resolve it from this test process's PATH).
	cmd := exec.Command("sh", "-c", `ssh "$@"`, "sh", "-T", "deploy@host.lan", "docker", "system", "dial-stdio")
	cmd.Env = append(os.Environ(), env...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("wrapper: %v\n%s", err, out)
	}
	raw, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatal(err)
	}
	args := strings.Split(strings.TrimSpace(string(raw)), "\n")
	want := []string{"-o", "UserKnownHostsFile=" + filepath.Join(dir, "known_hosts"),
		"-o", "GlobalKnownHostsFile=/dev/null", "-o", "StrictHostKeyChecking=yes",
		// Nothing in ssh_config may add trust or skip the check (Codex review
		// 2026-12-06 #7).
		"-o", "VerifyHostKeyDNS=no", "-o", "CheckHostIP=no", "-o", "UpdateHostKeys=no",
		"-o", "ControlMaster=no", "-o", "ControlPath=none", "-o", "KnownHostsCommand=none",
		"-T", "deploy@host.lan", "docker", "system", "dial-stdio"}
	if strings.Join(args, " ") != strings.Join(want, " ") {
		t.Fatalf("real ssh got %q\nwant %q", args, want)
	}

	// OpenSSH matches a non-22 port only in the bracketed "[host]:port" form
	// (Go's knownhosts parser below is more lenient, so check the text too).
	khRaw, err := os.ReadFile(filepath.Join(dir, "known_hosts"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(khRaw), "[host.lan]:2222 ssh-ed25519 ") {
		t.Errorf("known_hosts line = %q, want the [host.lan]:2222 form", khRaw)
	}

	// The trust file accepts the pinned key for host:port and refuses any other.
	cb, err := knownhosts.New(filepath.Join(dir, "known_hosts"))
	if err != nil {
		t.Fatal(err)
	}
	if err := cb("host.lan:2222", hostAddr("host.lan:2222"), key); err != nil {
		t.Errorf("pinned key refused: %v", err)
	}
	other, _ := pinnedHostKey(t)
	var ke *knownhosts.KeyError
	if err := cb("host.lan:2222", hostAddr("host.lan:2222"), other); !errors.As(err, &ke) || len(ke.Want) == 0 {
		t.Errorf("a different key must be a mismatch, got %v", err)
	}

	cleanup()
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("cleanup must remove the wrapper dir, stat err = %v", err)
	}
}

// An OpenSSH older than 8.5 refuses KnownHostsCommand as an unknown option, so
// it is passed only to a client that accepts it; the rest always are.
func TestPinnedTrustOptions_KnownHostsCommandOnlyWhenSupported(t *testing.T) {
	prev := sshSupportsOption
	t.Cleanup(func() { sshSupportsOption = prev })
	sshSupportsOption = func(string, string) bool { return false }
	old := pinnedTrustOptions("ssh")
	if strings.Contains(old, "KnownHostsCommand") {
		t.Errorf("an old ssh got KnownHostsCommand and would refuse to run: %q", old)
	}
	for _, o := range []string{"VerifyHostKeyDNS=no", "ControlPath=none", "ControlMaster=no", "StrictHostKeyChecking=yes"} {
		if !strings.Contains(old, "-o "+o) {
			t.Errorf("missing %s for an old ssh: %q", o, old)
		}
	}
	sshSupportsOption = func(string, string) bool { return true }
	if !strings.Contains(pinnedTrustOptions("ssh"), "-o KnownHostsCommand=none") {
		t.Error("a current ssh must get KnownHostsCommand=none")
	}
}

// The probe itself, against the ssh on this machine if there is one: a real
// option is accepted, a made-up one is not.
func TestSSHSupportsOption_RealClient(t *testing.T) {
	realSSH, err := exec.LookPath("ssh")
	if err != nil {
		t.Skip("no ssh client")
	}
	if !sshSupportsOption(realSSH, "ControlPath=none") {
		t.Error("ssh -G refused ControlPath=none")
	}
	if sshSupportsOption(realSSH, "DcNoSuchOption=1") {
		t.Error("the probe accepted an option ssh does not know")
	}
	// Every option the wrapper passes must be one this ssh accepts, or every
	// deploy through the wrapper fails before connecting.
	args := append([]string{"-G", "-F", "/dev/null"}, strings.Fields(pinnedTrustOptions(realSSH))...)
	if out, err := exec.Command(realSSH, append(args, "dc.invalid")...).CombinedOutput(); err != nil {
		t.Errorf("ssh refused the wrapper's options: %v\n%s", err, out)
	}
}

// Without a pinned key nothing changes: the system ssh and known_hosts decide.
func TestComposeHostEnv_SSHNoPinnedKeyKeepsPath(t *testing.T) {
	env, cleanup, err := ComposeHostEnv(&store.Host{Kind: "ssh", Address: "deploy@host.lan"})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	if v := envValue(env, "PATH"); v != "" {
		t.Errorf("no pinned key must not touch PATH, got %q", v)
	}
}

// A corrupt pinned key fails loudly instead of silently trusting known_hosts.
func TestComposeHostEnv_SSHBadPinnedKey(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no sh wrapper on Windows")
	}
	if _, _, err := ComposeHostEnv(&store.Host{Kind: "ssh", Name: "prod", Address: "deploy@host.lan", HostKey: "garbage"}); err == nil {
		t.Fatal("an unreadable pinned key must be an error")
	}
}

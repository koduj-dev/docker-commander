package docker

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"

	"github.com/koduj-dev/docker-commander/internal/store"
)

// ComposeHostEnv returns the environment additions that make the `docker compose`
// CLI target the given host's daemon, plus a cleanup func to call when the
// command finishes. For the local host it returns (nil, noop). For a TCP host
// with TLS it materialises the stored certs into a private temp dir and points
// DOCKER_CERT_PATH at it (the dir is removed by cleanup). For SSH it sets a
// DOCKER_HOST=ssh:// URL (the CLI tunnels via the system ssh client); when the
// host has a key pinned in Docker Commander, an ssh wrapper first on PATH makes
// that client verify against the pinned key only (#397).
func ComposeHostEnv(h *store.Host) (env []string, cleanup func(), err error) {
	noop := func() {}
	if err := refuseQuarantined(h); err != nil {
		return nil, noop, err
	}
	if h == nil || h.Kind == "" || h.Kind == "local" {
		return nil, noop, nil
	}
	switch h.Kind {
	case "tcp":
		if h.Address == "" {
			return nil, noop, fmt.Errorf("host %q has no address", h.Name)
		}
		env = []string{"DOCKER_HOST=" + h.Address}
		if h.TLSCA == "" && h.TLSCert == "" && h.TLSKey == "" {
			return env, noop, nil // plain (insecure) TCP
		}
		dir, err := writeTLSCerts(h)
		if err != nil {
			return nil, noop, err
		}
		env = append(env, "DOCKER_TLS_VERIFY=1", "DOCKER_CERT_PATH="+dir)
		return env, func() { _ = os.RemoveAll(dir) }, nil
	case "ssh":
		if h.Address == "" {
			return nil, noop, fmt.Errorf("host %q has no address", h.Name)
		}
		addr := h.Address
		if !strings.HasPrefix(addr, "ssh://") {
			addr = "ssh://" + addr
		}
		env = []string{"DOCKER_HOST=" + addr}
		if h.HostKey == "" || runtime.GOOS == "windows" {
			// No pinned key: the system ssh and ~/.ssh/known_hosts decide, as
			// before. Windows has no sh wrapper; documented in docs/hosts.md.
			return env, noop, nil
		}
		dir, err := pinnedSSHWrapper(h)
		if err != nil {
			return nil, noop, err
		}
		env = append(env, "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"))
		return env, func() { _ = os.RemoveAll(dir) }, nil
	default:
		return nil, noop, fmt.Errorf("unsupported host kind %q", h.Kind)
	}
}

// writeTLSCerts materialises a TCP host's PEM material into a 0700 temp dir as
// ca.pem / cert.pem / key.pem (0600) for the docker CLI's DOCKER_CERT_PATH. The
// caller removes the dir once the command returns, so the key isn't left on disk.
func writeTLSCerts(h *store.Host) (string, error) {
	dir, err := os.MkdirTemp("", "dc-compose-tls-*")
	if err != nil {
		return "", err
	}
	files := []struct {
		name, pem string
		mode      os.FileMode
	}{
		{"ca.pem", h.TLSCA, 0o600},
		{"cert.pem", h.TLSCert, 0o600},
		{"key.pem", h.TLSKey, 0o600},
	}
	for _, f := range files {
		if f.pem == "" {
			continue
		}
		if err := os.WriteFile(filepath.Join(dir, f.name), []byte(f.pem), f.mode); err != nil {
			_ = os.RemoveAll(dir)
			return "", err
		}
	}
	return dir, nil
}

// pinnedTrustOptions are the ssh options, after UserKnownHostsFile, that leave
// the pinned key as the ONLY source of trust. Options given on the command line
// beat ~/.ssh/config and /etc/ssh/ssh_config, which could otherwise add trust
// (VerifyHostKeyDNS, KnownHostsCommand), skip verification altogether by
// reusing an existing multiplexed connection (ControlMaster/ControlPath), or
// write learned keys somewhere (UpdateHostKeys).
func pinnedTrustOptions(realSSH string) string {
	opts := "-o GlobalKnownHostsFile=/dev/null -o StrictHostKeyChecking=yes" +
		" -o VerifyHostKeyDNS=no -o CheckHostIP=no -o UpdateHostKeys=no" +
		" -o ControlMaster=no -o ControlPath=none"
	// KnownHostsCommand is OpenSSH 8.5+; an older ssh refuses the unknown
	// option and would fail every deploy. Not IgnoreUnknown either: given here
	// it would replace the user's own IgnoreUnknown and break their config.
	// An ssh that doesn't know the option can't run a known-hosts command.
	if sshSupportsOption(realSSH, "KnownHostsCommand=none") {
		opts += " -o KnownHostsCommand=none"
	}
	return opts
}

// sshSupportsOption reports whether this ssh client accepts an -o option,
// asking it to print its configuration (-G, no connection) with no config file.
// A variable so tests can stand in for a client of either age.
var sshSupportsOption = func(realSSH, opt string) bool {
	return exec.Command(realSSH, "-G", "-F", "/dev/null", "-o", opt, "dc.invalid").Run() == nil
}

// pinnedSSHWrapper writes a private 0700 temp dir holding a known_hosts file
// with the host's pinned key and an `ssh` wrapper that runs the real ssh with
// only that file as its trust store. The docker CLI resolves `ssh` from PATH,
// so prepending the dir makes compose deploys follow the same trust decision
// as the dashboard's own SSH connection (pinned key wins, any other key is
// refused), instead of ~/.ssh/known_hosts (#397). The caller removes the dir.
func pinnedSSHWrapper(h *store.Host) (string, error) {
	key, _, _, _, err := ssh.ParseAuthorizedKey([]byte(h.HostKey))
	if err != nil {
		return "", fmt.Errorf("host %q: pinned host key is unreadable: %w", h.Name, err)
	}
	_, hostPort, err := parseSSHAddress(h.Address)
	if err != nil {
		return "", err
	}
	realSSH, err := exec.LookPath("ssh")
	if err != nil {
		return "", fmt.Errorf("host %q: ssh client not found: %w", h.Name, err)
	}
	dir, err := os.MkdirTemp("", "dc-compose-ssh-*")
	if err != nil {
		return "", err
	}
	kh := filepath.Join(dir, "known_hosts")
	// Line normalizes the address to the "[host]:port" form OpenSSH matches.
	line := knownhosts.Line([]string{hostPort}, key) + "\n"
	script := "#!/bin/sh\nexec " + shellQuote(realSSH) +
		" -o UserKnownHostsFile=" + shellQuote(kh) + " " + pinnedTrustOptions(realSSH) + " \"$@\"\n"
	if err := os.WriteFile(kh, []byte(line), 0o600); err != nil {
		_ = os.RemoveAll(dir)
		return "", err
	}
	if err := os.WriteFile(filepath.Join(dir, "ssh"), []byte(script), 0o700); err != nil {
		_ = os.RemoveAll(dir)
		return "", err
	}
	return dir, nil
}

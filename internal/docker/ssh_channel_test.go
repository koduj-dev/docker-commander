package docker

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"net"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

// channelSSHServer runs an in-process SSH server (no auth) that hands every
// channel open to onChannel, and returns its address.
func channelSSHServer(t *testing.T, onChannel func(ssh.NewChannel)) string {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	cfg := &ssh.ServerConfig{NoClientAuth: true}
	cfg.AddHostKey(signer)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				_, chans, reqs, err := ssh.NewServerConn(c, cfg)
				if err != nil {
					c.Close()
					return
				}
				go ssh.DiscardRequests(reqs)
				for ch := range chans {
					go onChannel(ch)
				}
			}()
		}
	}()
	return ln.Addr().String()
}

func shortChannelOpen(t *testing.T, d time.Duration) {
	t.Helper()
	old := sshChannelOpenTimeout
	sshChannelOpenTimeout = d
	t.Cleanup(func() { sshChannelOpenTimeout = old })
}

func (t *sshTunnel) state() (open int, closed bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.open, t.closed
}

// A peer that completes the handshake and then never answers a channel open
// held the dial — and the tunnel's use count — for ever, so a retired tunnel
// never closed. The open is now bounded: the dial fails and the dead SSH
// connection is closed.
func TestSSHChannelOpenThatNeverAnswersIsBounded(t *testing.T) {
	shortChannelOpen(t, 200*time.Millisecond)
	addr := channelSSHServer(t, func(ssh.NewChannel) {}) // never accepts nor rejects
	c, err := dialTestSSH(t, addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	tun := &sshTunnel{c: c}

	errc := make(chan error, 1)
	go func() {
		_, err := tun.dial(context.Background(), "unix", "/var/run/docker.sock")
		errc <- err
	}()
	select {
	case err := <-errc:
		if !errors.Is(err, errChannelOpenTimeout) {
			t.Fatalf("want the channel-open timeout, got %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a channel open the peer never answers must not block the dial")
	}
	open, closed := tun.state()
	if open != 0 || !closed {
		t.Fatalf("after the bound the use must be given back and the connection closed: open=%d closed=%v", open, closed)
	}
	if _, _, err := c.SendRequest("ping@test", true, nil); err == nil {
		t.Error("the SSH connection that stopped answering should be closed")
	}
}

// The caller giving up returns at once. If the peer is stuck the bound still
// closes the connection and gives the use back afterwards.
func TestSSHChannelOpenCancelledByTheCallerStillReleases(t *testing.T) {
	shortChannelOpen(t, 300*time.Millisecond)
	addr := channelSSHServer(t, func(ssh.NewChannel) {})
	c, err := dialTestSSH(t, addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	tun := &sshTunnel{c: c}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := tun.dial(ctx, "unix", "/x"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("want the caller's deadline, got %v", err)
	}
	if d := time.Since(start); d > 250*time.Millisecond {
		t.Fatalf("the dial outlived the caller's deadline by far: %v", d)
	}
	if !eventually(t, func() bool { o, cl := tun.state(); return o == 0 && cl }) {
		o, cl := tun.state()
		t.Fatalf("the abandoned open must still be bounded and released: open=%d closed=%v", o, cl)
	}
}

// A request cancelled while the peer is merely slow must not take the shared
// SSH connection down with it: the late channel is closed, the use is given
// back, and the tunnel keeps working.
func TestSSHChannelOpenCancelledOnASlowPeerKeepsTheConnection(t *testing.T) {
	shortChannelOpen(t, 5*time.Second)
	addr := channelSSHServer(t, func(nc ssh.NewChannel) {
		time.Sleep(150 * time.Millisecond)
		ch, reqs, err := nc.Accept()
		if err != nil {
			return
		}
		go ssh.DiscardRequests(reqs)
		_ = ch
	})
	c, err := dialTestSSH(t, addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	tun := &sshTunnel{c: c}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := tun.dial(ctx, "unix", "/x"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("want the caller's deadline, got %v", err)
	}
	if !eventually(t, func() bool { o, _ := tun.state(); return o == 0 }) {
		t.Fatal("the late channel's use was never given back")
	}
	if _, closed := tun.state(); closed {
		t.Fatal("a cancelled request closed the shared SSH connection")
	}
	conn, err := tun.dial(context.Background(), "unix", "/x")
	if err != nil {
		t.Fatalf("the tunnel should still work: %v", err)
	}
	_ = conn.Close()
}

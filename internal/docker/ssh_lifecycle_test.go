package docker

import (
	"context"
	"errors"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moby/moby/client"
	"golang.org/x/crypto/ssh"

	"github.com/koduj-dev/docker-commander/internal/store"
)

// #386: the prober's SSH dial ran under the manager-wide lock, so one SSH peer
// stalling its handshake froze Client() for every other host, local included.
func TestSSHClientForDialDoesNotBlockOtherHosts(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	sshID, err := st.CreateHost(t.Context(), &store.Host{Name: "stalled", Kind: "ssh", Address: "u@127.0.0.1:1"})
	if err != nil {
		t.Fatal(err)
	}
	otherID, err := st.CreateHost(t.Context(), &store.Host{Name: "other", Kind: "tcp", Address: "tcp://127.0.0.1:2"})
	if err != nil {
		t.Fatal(err)
	}
	m := NewManager(st)
	t.Cleanup(m.Close)
	release := make(chan struct{})
	dialing := make(chan struct{})
	m.dialSSH = func(*store.Host) (*ssh.Client, error) {
		close(dialing)
		<-release // a peer that accepted TCP and never finishes the handshake
		return nil, errors.New("gave up")
	}
	m.newClient = func(h *store.Host) (*client.Client, io.Closer, error) {
		c, err := client.New(client.WithHost(h.Address))
		return c, nil, err
	}
	h, _ := st.HostByID(t.Context(), sshID)
	go func() { _, _ = m.sshClientFor(sshID, h) }()
	<-dialing

	done := make(chan error, 1)
	go func() {
		_, err := m.Client(context.Background(), otherID)
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Client for another host: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Error("an SSH dial for one host blocked Client() for another — sshClientFor holds the manager lock across the dial")
	}
	close(release)
}

// #386: ssh.ClientConfig.Timeout bounds only the TCP connect. A peer that
// accepts and never sends its banner must still fail the dial in bounded time.
func TestSSHHandshakeIsBounded(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	var held []net.Conn
	var mu sync.Mutex
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			held = append(held, c) // accept, then say nothing (a tarpit)
			mu.Unlock()
		}
	}()
	t.Cleanup(func() {
		mu.Lock()
		defer mu.Unlock()
		for _, c := range held {
			c.Close()
		}
	})

	old := sshHandshakeTimeout
	sshHandshakeTimeout = 300 * time.Millisecond
	t.Cleanup(func() { sshHandshakeTimeout = old })

	cfg := &ssh.ClientConfig{User: "u", HostKeyCallback: ssh.InsecureIgnoreHostKey(), Timeout: 5 * time.Second}
	done := make(chan error, 1)
	go func() {
		c, err := sshDialHandshake(ln.Addr().String(), cfg)
		if c != nil {
			c.Close()
		}
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("a handshake against a silent peer should fail")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the SSH handshake against a silent peer was not bounded")
	}
}

// fakeSSH stands in for an *ssh.Client: Dial hands out one end of a pipe.
type fakeSSH struct {
	closed atomic.Int32
}

func (f *fakeSSH) Dial(_, _ string) (net.Conn, error) {
	a, b := net.Pipe()
	go func() { _, _ = io.Copy(io.Discard, b) }()
	return a, nil
}

func (f *fakeSSH) Close() error { f.closed.Add(1); return nil }

// #387: retiring a tunnel closes its SSH connection — at once when idle, and
// only after the last stream through it ends when one is still running (a log
// follow must not be cut because the client was evicted).
func TestSSHTunnelClosesWhenRetiredAndDrained(t *testing.T) {
	t.Run("idle", func(t *testing.T) {
		f := &fakeSSH{}
		tun := &sshTunnel{c: f}
		_ = tun.Close()
		if f.closed.Load() != 1 {
			t.Fatalf("an idle retired tunnel must close its SSH connection, closed=%d", f.closed.Load())
		}
		if _, err := tun.dial("unix", "/x"); err == nil {
			t.Error("dialing a closed tunnel should fail")
		}
	})
	t.Run("in use", func(t *testing.T) {
		f := &fakeSSH{}
		tun := &sshTunnel{c: f}
		conn, err := tun.dial("unix", "/x")
		if err != nil {
			t.Fatal(err)
		}
		_ = tun.Close()
		if f.closed.Load() != 0 {
			t.Fatal("retiring must not cut a connection still in use")
		}
		_ = conn.Close()
		_ = conn.Close() // a second Close must not release twice
		if f.closed.Load() != 1 {
			t.Fatalf("the SSH connection should close with the last stream, closed=%d", f.closed.Load())
		}
	})
}

type countingCloser struct{ n atomic.Int32 }

func (c *countingCloser) Close() error { c.n.Add(1); return nil }

// #387: whatever a cached client owns must be closed on every path that drops
// the client — Disconnect (host edit, failed Ping), Close, and the loser of a
// concurrent first connect.
func TestManagerClosesWhatAClientOwns(t *testing.T) {
	newMgr := func(t *testing.T) (*Manager, int64, *[]*countingCloser, *sync.Mutex) {
		m, id := managerFixture(t, "tcp://127.0.0.1:1")
		var mu sync.Mutex
		var made []*countingCloser
		m.newClient = func(h *store.Host) (*client.Client, io.Closer, error) {
			c, err := client.New(client.WithHost(h.Address))
			cc := &countingCloser{}
			mu.Lock()
			made = append(made, cc)
			mu.Unlock()
			time.Sleep(10 * time.Millisecond)
			return c, cc, err
		}
		return m, id, &made, &mu
	}
	t.Run("disconnect", func(t *testing.T) {
		m, id, made, _ := newMgr(t)
		if _, err := m.Client(context.Background(), id); err != nil {
			t.Fatal(err)
		}
		m.Disconnect(id)
		if (*made)[0].n.Load() != 1 {
			t.Error("Disconnect left the client's SSH connection open")
		}
	})
	t.Run("close", func(t *testing.T) {
		m, id, made, _ := newMgr(t)
		if _, err := m.Client(context.Background(), id); err != nil {
			t.Fatal(err)
		}
		m.Close()
		if (*made)[0].n.Load() != 1 {
			t.Error("Close left the client's SSH connection open")
		}
	})
	t.Run("race loser", func(t *testing.T) {
		m, id, made, mu := newMgr(t)
		var wg sync.WaitGroup
		for range 6 {
			wg.Add(1)
			go func() { defer wg.Done(); _, _ = m.Client(context.Background(), id) }()
		}
		wg.Wait()
		mu.Lock()
		defer mu.Unlock()
		open := 0
		for _, c := range *made {
			if c.n.Load() == 0 {
				open++
			}
		}
		if open != 1 {
			t.Errorf("exactly the cached client's connection should stay open, %d of %d are", open, len(*made))
		}
	})
}

// #387: one boundedWriter is both Stdout and Stderr of an SSH session, and
// x/crypto/ssh copies the two streams from separate goroutines. Run with -race.
func TestBoundedWriterIsSafeForConcurrentWrites(t *testing.T) {
	w := &boundedWriter{max: 1 << 20}
	var wg sync.WaitGroup
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 1000 {
				_, _ = w.Write([]byte("0123456789"))
			}
		}()
	}
	wg.Wait()
	if got := len(w.String()); got != 20000 {
		t.Errorf("lost writes: kept %d bytes, want 20000", got)
	}
}

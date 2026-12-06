package docker

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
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

// shortGrace shortens the retired-tunnel grace period for one test.
func shortGrace(t *testing.T, d time.Duration) {
	t.Helper()
	old := sshTunnelGrace
	sshTunnelGrace = d
	t.Cleanup(func() { sshTunnelGrace = old })
}

func eventually(t *testing.T, cond func() bool) bool {
	t.Helper()
	for range 100 {
		if cond() {
			return true
		}
		time.Sleep(10 * time.Millisecond)
	}
	return false
}

// #387: retiring a tunnel closes its SSH connection — after the grace period
// when idle, and only after the last stream through it ends when one is still
// running (a log follow must not be cut because the client was evicted).
func TestSSHTunnelClosesWhenRetiredAndDrained(t *testing.T) {
	shortGrace(t, 30*time.Millisecond)
	t.Run("idle", func(t *testing.T) {
		f := &fakeSSH{}
		tun := &sshTunnel{c: f}
		_ = tun.Close()
		if !eventually(t, func() bool { return f.closed.Load() == 1 }) {
			t.Fatalf("an idle retired tunnel must close its SSH connection, closed=%d", f.closed.Load())
		}
		if _, err := tun.dial(context.Background(), "unix", "/x"); err == nil {
			t.Error("dialing a closed tunnel should fail")
		}
	})
	t.Run("in use", func(t *testing.T) {
		f := &fakeSSH{}
		tun := &sshTunnel{c: f}
		conn, err := tun.dial(context.Background(), "unix", "/x")
		if err != nil {
			t.Fatal(err)
		}
		_ = tun.Close()
		time.Sleep(100 * time.Millisecond) // well past the grace period
		if f.closed.Load() != 0 {
			t.Fatal("retiring must not cut a connection still in use")
		}
		_ = conn.Close()
		_ = conn.Close() // a second Close must not release twice
		if !eventually(t, func() bool { return f.closed.Load() == 1 }) {
			t.Fatalf("the SSH connection should close after the last stream, closed=%d", f.closed.Load())
		}
	})
}

// Code mid-way through a multi-step operation can still hold a client the
// manager just evicted (a failed Ping, a host edit). Its next call must keep
// working through the retired tunnel, as it did before tunnels were closed at
// all, instead of failing with net.ErrClosed.
func TestRetiredTunnelStaysUsableDuringTheGracePeriod(t *testing.T) {
	shortGrace(t, 200*time.Millisecond)
	f := &fakeSSH{}
	tun := &sshTunnel{c: f}
	_ = tun.Close() // evicted while idle, between two calls of an operation
	time.Sleep(50 * time.Millisecond)
	conn, err := tun.dial(context.Background(), "unix", "/x")
	if err != nil {
		t.Fatalf("the evicted client's next call failed: %v", err)
	}
	time.Sleep(300 * time.Millisecond) // past the original countdown
	if f.closed.Load() != 0 {
		t.Fatal("a dial during the grace period must cancel the close")
	}
	_ = conn.Close()
	if !eventually(t, func() bool { return f.closed.Load() == 1 }) {
		t.Fatal("once idle again the retired tunnel must still close")
	}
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

// testSSHServer runs a minimal in-process SSH server (no auth) and returns its
// address. It answers every global request with false and refuses channels.
func testSSHServer(t *testing.T) string {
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
					_ = ch.Reject(ssh.Prohibited, "test server")
				}
			}()
		}
	}()
	return ln.Addr().String()
}

func dialTestSSH(t *testing.T, addr string) (*ssh.Client, error) {
	t.Helper()
	return sshDialHandshake(addr, &ssh.ClientConfig{User: "u", HostKeyCallback: ssh.InsecureIgnoreHostKey(), Timeout: 5 * time.Second})
}

// The handshake deadline must be lifted once the handshake is done: the SSH
// connection is long-lived, and a deadline left on it killed every stream
// sshHandshakeTimeout after the dial.
func TestSSHConnectionOutlivesTheHandshakeDeadline(t *testing.T) {
	old := sshHandshakeTimeout
	sshHandshakeTimeout = 200 * time.Millisecond
	t.Cleanup(func() { sshHandshakeTimeout = old })
	c, err := dialTestSSH(t, testSSHServer(t))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	time.Sleep(400 * time.Millisecond)
	if _, _, err := c.SendRequest("ping@test", true, nil); err != nil {
		t.Fatalf("the SSH connection died after the handshake deadline: %v", err)
	}
}

// A host edit (Disconnect) while the prober's dial is in flight must not let a
// connection made with the OLD settings end up cached: it is closed and the
// dial repeated from the current row.
func TestSSHDialOvertakenByAHostChangeIsNotCached(t *testing.T) {
	addr := testSSHServer(t)
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	id, err := st.CreateHost(t.Context(), &store.Host{Name: "h", Kind: "ssh", Address: "u@old:22"})
	if err != nil {
		t.Fatal(err)
	}
	m := NewManager(st)
	t.Cleanup(m.Close)
	dialing, release := make(chan struct{}), make(chan struct{})
	var mu sync.Mutex
	var addrs []string
	var conns []*ssh.Client
	m.dialSSH = func(h *store.Host) (*ssh.Client, error) {
		mu.Lock()
		addrs = append(addrs, h.HostKey)
		first := len(addrs) == 1
		mu.Unlock()
		if first {
			close(dialing)
			<-release
		}
		c, err := dialTestSSH(t, addr)
		mu.Lock()
		conns = append(conns, c)
		mu.Unlock()
		return c, err
	}
	h, _ := st.HostByID(t.Context(), id)
	done := make(chan *ssh.Client, 1)
	go func() { c, _ := m.sshClientFor(id, h); done <- c }()
	<-dialing
	editHost(t, st, id, "new-key")
	m.Disconnect(id)
	close(release)
	got := <-done

	mu.Lock()
	defer mu.Unlock()
	if len(addrs) != 2 || addrs[1] != "new-key" {
		t.Fatalf("the overtaken dial should be repeated with the new settings, dials: %v", addrs)
	}
	if got != conns[1] {
		t.Error("the caller should get the connection made with the new settings")
	}
	m.mu.Lock()
	cached := m.sshConns[id]
	m.mu.Unlock()
	if cached != conns[1] {
		t.Fatal("a connection dialled for the old host settings was cached")
	}
	if _, _, err := conns[0].SendRequest("ping@test", true, nil); err == nil {
		t.Error("the discarded connection should be closed")
	}
}

// editHost changes a host's settings the way re-trusting does (the pinned
// host key), which is what is followed by Disconnect in the handlers.
func editHost(t *testing.T, st *store.Store, id int64, key string) {
	t.Helper()
	if err := st.SetHostKey(t.Context(), id, key); err != nil {
		t.Fatal(err)
	}
}

// The caller loads the host row before calling sshClientFor. An edit landing
// between that read and the call must not be dialled as if it were current.
func TestSSHClientForRereadsTheHostAfterItsSnapshot(t *testing.T) {
	addr := testSSHServer(t)
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	id, err := st.CreateHost(t.Context(), &store.Host{Name: "h", Kind: "ssh", Address: "u@old:22"})
	if err != nil {
		t.Fatal(err)
	}
	m := NewManager(st)
	t.Cleanup(m.Close)
	var dialed string
	m.dialSSH = func(h *store.Host) (*ssh.Client, error) {
		dialed = h.HostKey
		return dialTestSSH(t, addr)
	}
	stale, _ := st.HostByID(t.Context(), id) // the caller's read
	editHost(t, st, id, "new-key")
	m.Disconnect(id)
	if _, err := m.sshClientFor(id, stale); err != nil {
		t.Fatal(err)
	}
	if dialed != "new-key" {
		t.Fatalf("dialled with host key %q, want the current one", dialed)
	}
}

// Client has the same race: a host edit while its client is being built must
// not leave a client for the old settings cached.
func TestClientBuildOvertakenByAHostChangeIsNotCached(t *testing.T) {
	m, id := managerFixture(t, "tcp://127.0.0.1:1")
	dialing, release := make(chan struct{}), make(chan struct{})
	var mu sync.Mutex
	var keys []string
	var built []*client.Client
	m.newClient = func(h *store.Host) (*client.Client, io.Closer, error) {
		mu.Lock()
		keys = append(keys, h.HostKey)
		first := len(keys) == 1
		mu.Unlock()
		if first {
			close(dialing)
			<-release
		}
		c, err := client.New(client.WithHost(h.Address))
		mu.Lock()
		built = append(built, c)
		mu.Unlock()
		return c, nil, err
	}
	done := make(chan *client.Client, 1)
	go func() { c, _ := m.Client(context.Background(), id); done <- c }()
	<-dialing
	editHost(t, m.store, id, "new-key")
	m.Disconnect(id)
	close(release)
	got := <-done
	mu.Lock()
	defer mu.Unlock()
	if len(keys) != 2 || keys[1] != "new-key" {
		t.Fatalf("the overtaken build should be repeated with the new settings, builds saw keys %v", keys)
	}
	if got != built[1] {
		t.Fatal("the client built with the old settings was returned/cached")
	}
}

// A failed health Ping evicts the client but changes no settings: an SSH dial
// in flight must still be used, not thrown away as "host changed" — on a
// flapping host that failed every dial.
func TestHealthEvictionDoesNotInvalidateAnInFlightDial(t *testing.T) {
	addr := testSSHServer(t)
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	id, err := st.CreateHost(t.Context(), &store.Host{Name: "h", Kind: "ssh", Address: "u@x:22"})
	if err != nil {
		t.Fatal(err)
	}
	m := NewManager(st)
	t.Cleanup(m.Close)
	dialing, release := make(chan struct{}), make(chan struct{})
	var dials atomic.Int32
	m.dialSSH = func(*store.Host) (*ssh.Client, error) {
		if dials.Add(1) == 1 {
			close(dialing)
			<-release
		}
		return dialTestSSH(t, addr)
	}
	h, _ := st.HostByID(t.Context(), id)
	done := make(chan error, 1)
	go func() { _, err := m.sshClientFor(id, h); done <- err }()
	<-dialing
	// What a failed Ping does: drop the client it pinged.
	pinged, err := client.New(client.WithHost("tcp://127.0.0.1:1"))
	if err != nil {
		t.Fatal(err)
	}
	m.mu.Lock()
	m.clients[id] = pinged
	m.mu.Unlock()
	m.evictClient(id, pinged)
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if n := dials.Load(); n != 1 {
		t.Errorf("a health eviction made the in-flight dial be repeated (%d dials)", n)
	}
}

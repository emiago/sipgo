package sip

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"math/big"
	"net"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/emiago/sipgo/fakes"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// streamConn is a scripted stream. Close does not stop writes, so a test sees
// every byte a connection would still send after it should have stopped.
type streamConn struct {
	fakes.TCPConn
	beforeWrite func() // runs before each write, without locks held

	mu           sync.Mutex
	failN        int
	failErr      error
	armed        bool // the next write fails with failN, failErr
	failed       bool
	afterFailure int // write calls that arrived after the failed one
	ops          []byte
	closed       bool
	deadlineErr  error // returned by SetWriteDeadline
}

func newStreamConn() *streamConn {
	return &streamConn{TCPConn: fakes.TCPConn{
		LAddr:  net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 5060},
		RAddr:  net.TCPAddr{IP: net.ParseIP("127.0.0.2"), Port: 5061},
		Reader: bytes.NewReader(nil),
	}}
}

func (c *streamConn) failNextWrite(n int, err error) {
	c.failN, c.failErr, c.armed = n, err, true
}

func (c *streamConn) Write(b []byte) (int, error) {
	if c.beforeWrite != nil {
		c.beforeWrite()
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ops = append(c.ops, 'W')
	if c.failed {
		c.afterFailure++
	}
	if c.armed {
		c.armed, c.failed = false, true
		return c.failN, c.failErr
	}
	return len(b), nil
}

func (c *streamConn) SetWriteDeadline(time.Time) error {
	c.mu.Lock()
	c.ops = append(c.ops, 'D')
	err := c.deadlineErr
	c.mu.Unlock()
	runtime.Gosched() // let other writers run between deadline and write
	return err
}

func (c *streamConn) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return net.ErrClosed
	}
	c.closed = true
	return nil
}

func (c *streamConn) isClosed() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closed
}

func (c *streamConn) writesAfterFailure() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.afterFailure
}

// pooledConn registers a connection over sock in a transport layer's TCP pool.
func pooledConn(t *testing.T, sock net.Conn) (*TransportLayer, *TCPConnection, string) {
	t.Helper()
	layer := NewTransportLayer(nil, NewParser(), nil)
	t.Cleanup(func() { _ = layer.Close() })
	conn := layer.tcp.newConnection(sock, 1+TransportIdleConnection)
	remote := sock.RemoteAddr().String()
	layer.tcp.pool.Add(remote, conn)
	return layer, conn, remote
}

// detachedConn is a connection that is in no pool.
func detachedConn(sock net.Conn) *TCPConnection {
	return (&TransportTCP{}).newConnection(sock, 1+TransportIdleConnection)
}

func TestTCPWriteFailureRetiresConnection(t *testing.T) {
	writeErr := errors.New("write failed")
	for _, tc := range []struct {
		name string
		n    int
		err  error
		want error
	}{
		{"error", 0, writeErr, writeErr},
		{"partial error", 1, writeErr, writeErr},
		{"short write", 1, nil, io.ErrShortWrite},
		{"zero write", 0, nil, io.ErrShortWrite},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sock := newStreamConn()
			sock.failNextWrite(tc.n, tc.err)
			layer, conn, remote := pooledConn(t, sock)

			require.ErrorIs(t, conn.WriteMsg(NewResponse(200, "OK")), tc.want)

			assert.Nil(t, layer.tcp.pool.Get(remote), "damaged connection can still be acquired")
			assert.True(t, sock.isClosed(), "damaged connection left open")

			// A holder of an earlier reference must not write to the damaged stream.
			require.Error(t, conn.WriteMsg(NewResponse(200, "OK")))
			assert.Zero(t, sock.writesAfterFailure())
		})
	}
}

func TestTCPWriteDeadlineFailureRetiresConnection(t *testing.T) {
	sock := newStreamConn()
	sock.deadlineErr = errors.New("deadline failed")
	layer, conn, remote := pooledConn(t, sock)
	conn.writeTimeout = time.Second

	require.ErrorIs(t, conn.WriteMsg(NewResponse(200, "OK")), sock.deadlineErr)

	assert.True(t, conn.retired.Load())
	assert.True(t, sock.isClosed())
	assert.Nil(t, layer.tcp.pool.Get(remote))
	sock.mu.Lock()
	defer sock.mu.Unlock()
	assert.Equal(t, "D", string(sock.ops), "wrote after the deadline failed")
}

func TestTCPConcurrentWritersDuringFailedWrite(t *testing.T) {
	sock := newStreamConn()
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	sock.beforeWrite = func() {
		once.Do(func() {
			close(entered)
			<-release
		})
	}
	sock.failNextWrite(1, errors.New("write failed"))
	_, conn, _ := pooledConn(t, sock)

	var wg sync.WaitGroup
	write := func() {
		defer wg.Done()
		_ = conn.WriteMsg(NewResponse(200, "OK"))
	}
	wg.Add(1)
	go write()
	<-entered // the first writer is inside the socket write
	for range 7 {
		wg.Add(1)
		go write()
	}
	close(release)
	wg.Wait()

	assert.Zero(t, sock.writesAfterFailure(), "writes reached the stream after a failed write")
}

func TestTCPConcurrentWritesKeepTheirOwnDeadline(t *testing.T) {
	sock := newStreamConn()
	_, conn, _ := pooledConn(t, sock)
	conn.writeTimeout = time.Minute

	const writers, each = 8, 25
	var wg sync.WaitGroup
	for range writers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range each {
				assert.NoError(t, conn.WriteMsg(NewResponse(200, "OK")))
			}
		}()
	}
	wg.Wait()

	// Every write must directly follow its own deadline.
	sock.mu.Lock()
	defer sock.mu.Unlock()
	require.Equal(t, strings.Repeat("DW", writers*each), string(sock.ops))
}

// blockedWriteConn reports when a write starts; the pipe behind it never reads.
type blockedWriteConn struct {
	net.Conn
	entered chan struct{}
	once    sync.Once
}

func (c *blockedWriteConn) Write(b []byte) (int, error) {
	c.once.Do(func() { close(c.entered) })
	return c.Conn.Write(b)
}

func TestTCPCloseInterruptsBlockedWriter(t *testing.T) {
	local, peer := net.Pipe()
	t.Cleanup(func() { _ = peer.Close() })
	sock := &blockedWriteConn{Conn: local, entered: make(chan struct{})}
	layer, conn, remote := pooledConn(t, sock)

	written := make(chan error, 1)
	go func() { written <- conn.WriteMsg(NewResponse(200, "OK")) }()
	<-sock.entered

	closed := make(chan error, 1)
	go func() { closed <- conn.Close() }()
	for _, ch := range []chan error{closed, written} {
		select {
		case <-ch:
		case <-time.After(10 * time.Second):
			t.Fatal("Close or the interrupted writer is stuck behind the blocked write")
		}
	}
	assert.Nil(t, layer.tcp.pool.Get(remote))
}

// retiredConn is a retired connection that is in no pool.
func retiredConn(t *testing.T) *TCPConnection {
	t.Helper()
	sock := newStreamConn()
	sock.failNextWrite(0, errors.New("write failed"))
	conn := detachedConn(sock)
	require.Error(t, conn.WriteMsg(NewResponse(200, "OK")))
	return conn
}

func TestConnectionPoolRejectsRetiredConnection(t *testing.T) {
	raddr := Addr{IP: net.ParseIP("127.0.0.2"), Port: 5061}
	key := raddr.String()

	t.Run("get", func(t *testing.T) {
		pool := newConnectionPool()
		stale := retiredConn(t)
		pool.Add(key, stale)
		refs := stale.Ref(0)

		require.Nil(t, pool.Get(key))
		assert.Zero(t, pool.Size(), "retired connection stays pooled")
		assert.Equal(t, refs, stale.Ref(0), "retired connection was referenced")
	})

	t.Run("singleflight skips pooled retired connection", func(t *testing.T) {
		pool := newConnectionPool()
		pool.Add(key, retiredConn(t))
		fresh := detachedConn(newStreamConn())

		calls := 0
		got, err := pool.addSingleflight(raddr, Addr{}, true, false, func() (Connection, error) {
			calls++
			return fresh, nil
		})
		require.NoError(t, err)
		assert.Same(t, fresh, got)
		assert.Equal(t, 1, calls)
		assert.Same(t, fresh, pool.getUnref(key))
	})

	t.Run("singleflight result retired before it is referenced", func(t *testing.T) {
		pool := newConnectionPool()
		fresh := detachedConn(newStreamConn())

		calls := 0
		got, err := pool.addSingleflight(raddr, Addr{}, true, false, func() (Connection, error) {
			calls++
			if calls == 1 {
				return retiredConn(t), nil
			}
			return fresh, nil
		})
		require.NoError(t, err)
		assert.Same(t, fresh, got)
		assert.Equal(t, 2, calls)
		assert.Equal(t, 1, pool.Size())
		assert.Same(t, fresh, pool.getUnref(key))
	})

	t.Run("singleflight gives up when every new connection is retired", func(t *testing.T) {
		pool := newConnectionPool()

		calls := 0
		got, err := pool.addSingleflight(raddr, Addr{}, true, false, func() (Connection, error) {
			calls++
			return retiredConn(t), nil
		})
		require.ErrorIs(t, err, errConnRetired)
		assert.Nil(t, got)
		assert.Equal(t, 2, calls)
		assert.Zero(t, pool.Size())
	})
}

func TestTCPRetirementKeepsReplacementAndReferences(t *testing.T) {
	oldSock := newStreamConn()
	oldSock.failNextWrite(1, errors.New("write failed"))
	layer, old, remote := pooledConn(t, oldSock)
	old.Ref(1) // a transaction still holds the connection

	nextSock := newStreamConn()
	next := layer.tcp.newConnection(nextSock, 1+TransportIdleConnection)
	layer.tcp.pool.Add(remote, next)

	require.Error(t, old.WriteMsg(NewResponse(200, "OK")))
	assert.Same(t, next, layer.tcp.pool.getUnref(remote), "replacement was evicted")
	assert.False(t, nextSock.isClosed())
	assert.Equal(t, 3, old.Ref(0), "retirement changed the reference count")

	// The reader's cleanup is a hard close: Close zeroes the count, so the
	// transaction's later release takes it below zero. TryClose logs that and
	// closes nothing.
	require.NoError(t, layer.tcp.pool.CloseAndDelete(old, remote))
	assert.Same(t, next, layer.tcp.pool.getUnref(remote), "cleanup evicted the replacement")
	assert.False(t, nextSock.isClosed())
	assert.Zero(t, old.Ref(0), "reader cleanup is no longer a hard close")

	ref, err := old.TryClose()
	require.NoError(t, err)
	assert.Zero(t, ref)
	assert.Equal(t, -1, old.Ref(0))
	assert.False(t, nextSock.isClosed(), "releasing the old connection closed the replacement")
}

func TestTCPPartialWriteRetiresStream(t *testing.T) {
	local, peer := net.Pipe()
	t.Cleanup(func() { _ = local.Close(); _ = peer.Close() })
	conn := detachedConn(local)
	// The deadline starts when the write does, before the peer reads the
	// prefix, so leave room for a slow scheduler.
	conn.writeTimeout = 500 * time.Millisecond

	// Bounds the peer's reads; a closed pipe rejects deadlines, so set it now.
	require.NoError(t, peer.SetReadDeadline(time.Now().Add(10*time.Second)))

	msg := NewResponse(200, "OK")
	require.Greater(t, len(msg.String()), 10)

	written := make(chan error, 1)
	go func() { written <- conn.WriteMsg(msg) }()

	// The peer takes a prefix of the message and then stops reading, so the
	// rest of the write can only time out.
	prefix := make([]byte, 10)
	_, err := io.ReadFull(peer, prefix)
	require.NoError(t, err)
	assert.Equal(t, msg.String()[:10], string(prefix))

	select {
	case err = <-written:
	case <-time.After(10 * time.Second):
		t.Fatal("write did not fail after the peer stopped reading")
	}
	require.Error(t, err)
	assert.True(t, conn.retired.Load(), "connection with a partial message was not retired")

	// A later write must fail without sending anything.
	require.ErrorIs(t, conn.WriteMsg(msg), net.ErrClosed)

	// Retirement closed the pipe, so the peer sees the end of the stream and
	// none of the unsent remainder or the second message.
	n, err := peer.Read(make([]byte, 4096))
	assert.Zero(t, n, "bytes reached the peer after the partial write")
	assert.ErrorIs(t, err, io.EOF)
}

func TestTCPKeepaliveWriteFailureCleanup(t *testing.T) {
	sock := newStreamConn()
	sock.Reader = strings.NewReader("\r\n\r\n") // a ping
	sock.failNextWrite(1, errors.New("pong failed"))
	layer, conn, remote := pooledConn(t, sock)

	layer.tcp.readConnection(conn, sock.LocalAddr().String(), remote, func(Message) {})

	assert.Nil(t, layer.tcp.pool.Get(remote))
	assert.True(t, sock.isClosed())
	require.Error(t, conn.WriteMsg(NewResponse(200, "OK")))
	assert.Zero(t, sock.writesAfterFailure())
}

func TestTCPHealthyConnectionIsReused(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })
	accepted := make(chan net.Conn, 1)
	go func() {
		c, _ := listener.Accept()
		accepted <- c
	}()

	layer := NewTransportLayer(nil, NewParser(), nil)
	t.Cleanup(func() { _ = layer.Close() })
	layer.tcp.connectionReuse = true
	raddr := Addr{IP: net.ParseIP("127.0.0.1"), Port: listener.Addr().(*net.TCPAddr).Port}

	ctx := context.Background()
	first, err := layer.tcp.CreateConnection(ctx, Addr{}, raddr, func(Message) {})
	require.NoError(t, err)
	second, err := layer.tcp.CreateConnection(ctx, Addr{}, raddr, func(Message) {})
	require.NoError(t, err)
	require.Same(t, first, second)

	trying, ringing := NewResponse(100, "Trying"), NewResponse(180, "Ringing")
	require.NoError(t, first.WriteMsg(trying))
	require.NoError(t, second.WriteMsg(ringing))
	assert.Same(t, first, layer.tcp.pool.Get(raddr.String()))

	peer := <-accepted
	require.NotNil(t, peer)
	t.Cleanup(func() { _ = peer.Close() })
	require.NoError(t, peer.SetReadDeadline(time.Now().Add(10*time.Second)))
	want := trying.String() + ringing.String()
	got := make([]byte, len(want))
	_, err = io.ReadFull(peer, got)
	require.NoError(t, err)
	assert.Equal(t, want, string(got))
}

func testTLSConfigs(t *testing.T) (server, client *tls.Config) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	require.NoError(t, err)
	server = &tls.Config{
		Certificates:           []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}},
		SessionTicketsDisabled: true, // the server would otherwise block writing tickets nobody reads
	}
	return server, &tls.Config{InsecureSkipVerify: true}
}

// rawConn counts the writes a TLS client makes to its transport.
type rawConn struct {
	net.Conn
	mu       sync.Mutex
	writes   int
	closed   bool
	failNext bool
}

func (c *rawConn) Write(b []byte) (int, error) {
	c.mu.Lock()
	c.writes++
	fail := c.failNext
	c.failNext = false
	c.mu.Unlock()
	if fail {
		return 1, errors.New("injected write failure")
	}
	return c.Conn.Write(b)
}

func (c *rawConn) Close() error {
	c.mu.Lock()
	c.closed = true
	c.mu.Unlock()
	return c.Conn.Close()
}

func (c *rawConn) state() (writes int, closed bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.writes, c.closed
}

func TestTLSWriteFailureRetiresConnection(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(*rawConn, *TCPConnection)
	}{
		{"write error", func(raw *rawConn, _ *TCPConnection) { raw.failNext = true }},
		// The peer stops reading after the handshake, so the write can only time out.
		{"write timeout", func(_ *rawConn, conn *TCPConnection) { conn.writeTimeout = 20 * time.Millisecond }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			serverConfig, clientConfig := testTLSConfigs(t)
			clientEnd, serverEnd := net.Pipe()
			t.Cleanup(func() { _ = clientEnd.Close(); _ = serverEnd.Close() })
			go func() { _ = tls.Server(serverEnd, serverConfig).Handshake() }()
			raw := &rawConn{Conn: clientEnd}
			client := tls.Client(raw, clientConfig)
			require.NoError(t, clientEnd.SetDeadline(time.Now().Add(10*time.Second)))
			require.NoError(t, client.Handshake())
			require.NoError(t, clientEnd.SetDeadline(time.Time{}))

			layer, conn, remote := pooledConn(t, client)
			tc.setup(raw, conn)
			before, _ := raw.state()

			require.Error(t, conn.WriteMsg(NewResponse(200, "OK")))

			// Close would send close_notify into the damaged stream.
			writes, closed := raw.state()
			assert.Equal(t, before+1, writes, "wrote to the stream after the failed write")
			assert.True(t, closed)
			assert.Nil(t, layer.tcp.pool.Get(remote))
			require.Error(t, conn.WriteMsg(NewResponse(200, "OK")))
			writes, _ = raw.state()
			assert.Equal(t, before+1, writes)
		})
	}
}

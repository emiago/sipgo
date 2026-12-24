package sip

import (
	"errors"
	"io"
	"net"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestTCPZeroByteWriteTimeoutAbortsUnknownConnection(t *testing.T) {
	local, peer := net.Pipe()
	defer local.Close()
	defer peer.Close()
	conn := (&TransportTCP{}).newConnection(local, 1)

	if err := local.SetWriteDeadline(time.Now()); err != nil {
		t.Fatal(err)
	}
	n, err := conn.Write([]byte("\r\n"))
	if n != 0 {
		t.Fatalf("first write wrote %d bytes, want zero", n)
	}
	requireDeadlineExceeded(t, err)
	if _, err := conn.Write([]byte("\r\n")); !errors.Is(err, net.ErrClosed) {
		t.Fatalf("write after zero-byte timeout: %v, want closed connection", err)
	}
}

func TestTCPZeroByteWriteTimeoutKeepsPlainConnection(t *testing.T) {
	listener, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	defer listener.Close()
	local, err := net.DialTCP("tcp4", nil, listener.Addr().(*net.TCPAddr))
	require.NoError(t, err)
	defer local.Close()
	peer, err := listener.AcceptTCP()
	require.NoError(t, err)
	defer peer.Close()

	conn := (&TransportTCP{}).newConnection(local, 1)
	pool := newConnectionPool()
	addr := conn.RemoteAddr().String()
	pool.Add(addr, conn)

	require.NoError(t, local.SetWriteDeadline(time.Now().Add(-time.Second)))
	n, err := conn.Write([]byte("first"))
	require.Zero(t, n)
	require.ErrorIs(t, err, os.ErrDeadlineExceeded)

	reused := pool.Get(addr)
	require.Same(t, conn, reused)
	defer reused.TryClose()
	require.NoError(t, local.SetWriteDeadline(time.Now().Add(time.Second)))
	_, err = conn.Write([]byte("second"))
	require.NoError(t, err)
	require.NoError(t, peer.SetReadDeadline(time.Now().Add(time.Second)))
	var received [6]byte
	_, err = io.ReadFull(peer, received[:])
	require.NoError(t, err)
	require.Equal(t, "second", string(received[:]))
}

// Embedding should preserve the write abort state consulted by the pool.
type wrappedTCPConnection struct {
	*TCPConnection
}

func TestTCPPartialWriteAbortsConnection(t *testing.T) {
	local, peer := net.Pipe()
	t.Cleanup(func() { _ = local.Close() })
	t.Cleanup(func() { _ = peer.Close() })
	conn := (&TransportTCP{}).newConnection(local, 3)
	pool := newConnectionPool()
	addr := conn.RemoteAddr().String()
	wrapped := &wrappedTCPConnection{conn}
	pool.Add(addr, wrapped)

	first := make(chan error, 1)
	go func() { first <- conn.WriteMsg(NewResponse(200, "OK")) }()
	if err := peer.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	// Force a timeout only after the peer has received an incomplete message.
	prefix := make([]byte, len("SIP/2.0 "))
	if _, err := io.ReadFull(peer, prefix); err != nil || string(prefix) != "SIP/2.0 " {
		t.Fatalf("partial response: prefix=%q, err=%v", prefix, err)
	}
	if err := local.SetWriteDeadline(time.Now()); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-first:
		requireDeadlineExceeded(t, err)
	case <-time.After(time.Second):
		t.Fatal("partial write did not time out")
	}
	if old := pool.Get(addr); old != nil {
		_, _ = old.TryClose()
		t.Error("pool returned connection with an incomplete SIP response")
	}
	// Give a non-aborted socket time to attempt the next write.
	if err := local.SetWriteDeadline(time.Now().Add(time.Second)); err != nil && !errors.Is(err, io.ErrClosedPipe) {
		t.Fatal(err)
	}

	next := make(chan error, 1)
	go func() { next <- conn.WriteMsg(NewResponse(486, "Busy Here")) }()
	var extra [1]byte
	if n, err := peer.Read(extra[:]); n != 0 || !errors.Is(err, io.EOF) {
		t.Errorf("peer received %d extra byte(s), err=%v, want EOF after the partial response", n, err)
	}
	select {
	case err := <-next:
		if !errors.Is(err, net.ErrClosed) {
			t.Errorf("write after incomplete SIP response: %v, want closed connection", err)
		}
	case <-time.After(time.Second):
		t.Fatal("later write did not return")
	}
	if err := pool.CloseAndDelete(wrapped, addr); err != nil {
		t.Fatal(err)
	}
	if ref, err := conn.TryClose(); ref != 0 || err != nil || conn.Ref(0) != 0 {
		t.Errorf("releasing the aborted connection after pool cleanup: ref=%d, remaining=%d, err=%v", ref, conn.Ref(0), err)
	}
}

func TestTCPCloseInterruptsBlockedWrite(t *testing.T) {
	local, peer := net.Pipe()
	t.Cleanup(func() { _ = local.Close() })
	t.Cleanup(func() { _ = peer.Close() })

	probe := &activeWriteProbe{Conn: local, started: make(chan struct{})}
	conn := (&TransportTCP{}).newConnection(probe, 1)
	wrote := make(chan error, 1)
	go func() { wrote <- conn.WriteMsg(NewResponse(200, "OK")) }()
	select {
	case <-probe.started:
	case <-time.After(time.Second):
		t.Fatal("write did not reach the socket")
	}

	closed := make(chan error, 1)
	go func() { closed <- conn.Close() }()
	select {
	case err := <-closed:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("Close blocked behind a write with no timeout")
	}
	select {
	case err := <-wrote:
		if !errors.Is(err, io.ErrClosedPipe) {
			t.Fatalf("blocked write returned %v, want closed pipe", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Close did not interrupt the write")
	}
}

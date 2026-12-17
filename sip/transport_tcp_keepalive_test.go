package sip

import (
	"bytes"
	"io"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestReadConnectionKeepAliveMidMessage feeds the read loop a message split so
// that a CRLF of it, or just its LF, arrives as a read of its own. That read
// used to be taken for an RFC 5626 keep alive and dropped, so the message lost
// bytes, the next one failed to frame and the connection was closed.
//
// The split point is TCP's choice, so every CRLF in the message, body included,
// is tried.
func TestReadConnectionKeepAliveMidMessage(t *testing.T) {
	first := bytes.Replace(testRawOptions("mid-message"),
		[]byte("Content-Length: 0\r\n\r\n"), []byte("Content-Length: 4\r\n\r\nhi\r\n"), 1)
	second := testRawOptions("after-the-split")

	for i := 0; i+1 < len(first); i++ {
		if first[i] != '\r' || first[i+1] != '\n' {
			continue
		}
		rest := append(append([]byte{}, first[i+2:]...), second...)
		for _, start := range []int{i + 1, i} {
			callIDs := readConnectionOverPipe(t, 2, first[:start], first[start:i+2], rest)
			require.Equal(t, []string{"mid-message", "after-the-split"}, callIDs,
				"a read of %q alone at byte %d lost a message", first[start:i+2], start)
		}
	}
}

// readConnectionOverPipe drives readConnection over a net.Pipe, which is
// unbuffered, so one Write is one Read and the test picks the read boundaries.
// It returns the Call-ID of every message handed to the handler, giving up once
// it has want of them or the connection has gone quiet.
func readConnectionOverPipe(t *testing.T, want int, writes ...[]byte) []string {
	t.Helper()

	tcp := &TransportTCP{}
	tcp.init(NewParser())

	serverConn, clientConn := net.Pipe()
	defer clientConn.Close()

	got := make(chan Message, 8)
	go tcp.readConnection(&TCPConnection{Conn: serverConn, refcount: 1},
		serverConn.LocalAddr().String(), serverConn.RemoteAddr().String(),
		func(msg Message) { got <- msg })

	// Discard anything written back, so a pong cannot block the read loop.
	go func() {
		buf := make([]byte, 64)
		for {
			if _, err := clientConn.Read(buf); err != nil {
				return
			}
		}
	}()

	for _, w := range writes {
		require.NoError(t, clientConn.SetWriteDeadline(time.Now().Add(2*time.Second)))
		_, err := clientConn.Write(w)
		require.NoError(t, err)
	}

	var callIDs []string
	for len(callIDs) < want {
		select {
		case msg := <-got:
			callID := msg.CallID()
			require.NotNil(t, callID)
			callIDs = append(callIDs, callID.Value())
		case <-time.After(2 * time.Second):
			return callIDs
		}
	}
	return callIDs
}

// TestTCPConnectionSendsDoubleCRLFPing covers the sending half of RFC 5626
// section 3.5.1 (#224): an idle TCP connection with a positive PingInterval
// writes a double CRLF, which the peer answers with a single CRLF.
func TestTCPConnectionSendsDoubleCRLFPing(t *testing.T) {
	server, client := net.Pipe()
	defer server.Close()

	tr := &TransportTCP{PingInterval: 20 * time.Millisecond}
	tr.init(NewParser())
	c := tr.newConnection(client, 1)
	defer c.Close()

	require.NoError(t, server.SetReadDeadline(time.Now().Add(2*time.Second)))
	buf := make([]byte, 4)
	_, err := io.ReadFull(server, buf)
	require.NoError(t, err)
	require.Equal(t, "\r\n\r\n", string(buf))
}

// TestTCPConnectionPingDisabledByDefault keeps the keep-alive opt-in: without
// a PingInterval an idle connection stays silent.
func TestTCPConnectionPingDisabledByDefault(t *testing.T) {
	server, client := net.Pipe()
	defer server.Close()

	tr := &TransportTCP{}
	tr.init(NewParser())
	c := tr.newConnection(client, 1)
	defer c.Close()

	require.NoError(t, server.SetReadDeadline(time.Now().Add(100*time.Millisecond)))
	buf := make([]byte, 4)
	n, err := server.Read(buf)
	require.Error(t, err)
	var netErr net.Error
	require.ErrorAs(t, err, &netErr)
	require.True(t, netErr.Timeout(), "idle connection wrote %d bytes, want silence", n)
}

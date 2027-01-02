package sip

import (
	"context"
	"net"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestUDPPrepareRegistersListener covers the ordering #367 describes: the
// listener has to be in the connection pool before the server signals
// readiness, because the woken caller's request carries the listener's own
// host:port in its Via and would otherwise bind that address a second time.
func TestUDPPrepareRegistersListener(t *testing.T) {
	socket, err := net.ListenPacket("udp", "127.0.0.1:0")
	require.NoError(t, err)
	defer socket.Close()
	addr := socket.LocalAddr().String()

	tp := NewTransportLayer(net.DefaultResolver, NewParser(), nil)
	tp.PrepareUDP(socket)

	c, err := tp.GetConnection("udp", addr)
	require.NoError(t, err)
	require.NotNil(t, c, "PrepareUDP must register the listener in the pool")
	require.Equal(t, addr, c.LocalAddr().String())
}

// TestClientRequestReusesPreparedListener is the regression test for #367: with
// the listener prepared, a request whose local address is the listener's own
// reuses it instead of calling bind on an address that is already bound, which
// fails with EADDRINUSE.
func TestClientRequestReusesPreparedListener(t *testing.T) {
	socket, err := net.ListenPacket("udp", "127.0.0.1:0")
	require.NoError(t, err)
	defer socket.Close()
	listenerAddr := socket.LocalAddr().String()

	tp := NewTransportLayer(net.DefaultResolver, NewParser(), nil)
	tp.PrepareUDP(socket)

	raw := strings.Join([]string{
		"REGISTER sip:127.0.0.1:5060 SIP/2.0",
		"Via: SIP/2.0/UDP " + listenerAddr + ";branch=z9hG4bK-prepare-1",
		"From: <sip:alice@example.com>;tag=from1",
		"To: <sip:alice@example.com>",
		"Call-ID: prepare-listener-test",
		"CSeq: 1 REGISTER",
		"Content-Length: 0",
		"",
		"",
	}, "\r\n")

	msg, err := ParseMessage([]byte(raw))
	require.NoError(t, err)
	req := msg.(*Request)
	req.SetTransport("UDP")
	req.Laddr = testCreateAddr(t, listenerAddr)

	c, err := tp.ClientRequestConnection(context.Background(), req)
	require.NoError(t, err, "a request for the listener's own address must reuse it")
	require.Equal(t, listenerAddr, c.LocalAddr().String())
}

package sipgo

import (
	"errors"
	"io"
	"net"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/emiago/sipgo/sip"
	"github.com/stretchr/testify/require"
)

func requireWriteFailureRetiresStream(t *testing.T, transport *sip.TransportLayer, network string, client net.Conn, conn sip.Connection, probe *streamWriteProbe) {
	t.Helper()
	// Inject a socket timeout after the secure or WebSocket handshake finishes.
	writes, deadlines := probe.writes.Load(), probe.writeDeadlines.Load()
	probe.failWrites.Store(true)
	require.ErrorIs(t, conn.WriteMsg(sip.NewResponse(200, "OK")), os.ErrDeadlineExceeded)
	require.Equal(t, writes+1, probe.writes.Load(), "abort must not attempt another socket write")
	// Go's crypto/tls closeNotify sets a write deadline before attempting the alert.
	// The deadline count also catches an alert that fails before reaching the socket.
	require.Equal(t, deadlines+1, probe.writeDeadlines.Load(), "abort must not set a TLS close_notify deadline")
	require.EqualValues(t, 1, probe.closes.Load())
	require.ErrorIs(t, conn.WriteMsg(sip.NewResponse(486, "Busy Here")), net.ErrClosed)

	reused, err := transport.GetConnection(network, client.LocalAddr().String())
	require.Nil(t, reused)
	require.Error(t, err)

	require.NoError(t, client.SetReadDeadline(time.Now().Add(time.Second)))
	var data [1]byte
	n, err := client.Read(data[:])
	require.Zero(t, n)
	require.True(t, errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF),
		"peer must see the connection close, got %v", err)
}

type streamWriteListener struct {
	net.Listener
	probes chan<- *streamWriteProbe
}

func (l *streamWriteListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	probe := &streamWriteProbe{Conn: conn}
	l.probes <- probe
	return probe, nil
}

type streamWriteProbe struct {
	net.Conn
	failWrites     atomic.Bool
	writes         atomic.Int32
	writeDeadlines atomic.Int32
	closes         atomic.Int32
}

func (c *streamWriteProbe) SetWriteDeadline(deadline time.Time) error {
	c.writeDeadlines.Add(1)
	return c.Conn.SetWriteDeadline(deadline)
}

func (c *streamWriteProbe) Write(b []byte) (int, error) {
	c.writes.Add(1)
	if c.failWrites.Load() {
		return 0, os.ErrDeadlineExceeded
	}
	return c.Conn.Write(b)
}

func (c *streamWriteProbe) Close() error {
	c.closes.Add(1)
	return c.Conn.Close()
}

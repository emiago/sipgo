package sip

import (
	"context"
	"crypto/tls"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestTLSCreateConnectionAbortsOnWriteFailure(t *testing.T) {
	// The peer provides a real TLS handshake with a test certificate.
	peer := httptest.NewTLSServer(http.NotFoundHandler())
	defer peer.Close()
	addr := peer.Listener.Addr().(*net.TCPAddr)

	transport := &TransportTLS{TransportTCP: &TransportTCP{}}
	config := peer.Client().Transport.(*http.Transport).TLSClientConfig
	transport.init(NewParser(), config)
	defer transport.Close()
	dialTLS := transport.tlsClient
	var probe *tlsDialWriteProbe
	transport.tlsClient = func(raw net.Conn, hostname string) *tls.Conn {
		probe = &tlsDialWriteProbe{Conn: raw}
		return dialTLS(probe, hostname)
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	conn, err := transport.CreateConnection(ctx, Addr{}, Addr{IP: addr.IP, Port: addr.Port}, func(Message) {})
	require.NoError(t, err)
	defer conn.TryClose()

	require.NotNil(t, probe)
	probe.failWrites.Store(true)
	require.ErrorIs(t, conn.WriteMsg(NewResponse(200, "OK")), os.ErrDeadlineExceeded)
	require.True(t, probe.closed.Load(), "outbound TLS write failure must close the underlying socket")
	require.Nil(t, transport.GetConnection(addr.String()))
	require.ErrorIs(t, conn.WriteMsg(NewResponse(486, "Busy Here")), net.ErrClosed)
}

type tlsDialWriteProbe struct {
	net.Conn
	failWrites atomic.Bool
	closed     atomic.Bool
}

func (c *tlsDialWriteProbe) Write(b []byte) (int, error) {
	if c.failWrites.Load() {
		return 0, os.ErrDeadlineExceeded
	}
	return c.Conn.Write(b)
}

func (c *tlsDialWriteProbe) Close() error {
	c.closed.Store(true)
	return c.Conn.Close()
}

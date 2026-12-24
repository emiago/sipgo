package sipgo

import (
	"crypto/tls"
	"net"
	"testing"
	"time"

	"github.com/emiago/sipgo/sip"
	"github.com/stretchr/testify/require"
)

func TestServeTLSAbortsUnderlyingConnectionOnWriteFailure(t *testing.T) {
	rawListener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer rawListener.Close()

	probes := make(chan *streamWriteProbe, 1)
	listener := &streamWriteListener{Listener: rawListener, probes: probes}
	serverConfig := testServerTlsConfig(t)
	// Keep TLS 1.3 session tickets out of the application-write counters.
	serverConfig.SessionTicketsDisabled = true

	ua, err := NewUA(WithUserAgentTransportLayerOptions(sip.WithTransportLayerTransports(sip.TransportsConfig{
		TLS: &sip.TransportTLS{TransportTCP: &sip.TransportTCP{WriteTimeout: time.Second}},
	})))
	require.NoError(t, err)
	defer ua.Close()
	server, err := NewServer(ua)
	require.NoError(t, err)
	served := make(chan error, 1)
	go func() { served <- server.ServeTLS(tls.NewListener(listener, serverConfig)) }()

	clientConfig := testClientTlsConfig(t)
	clientConfig.ServerName = "127.1.1.100" // The identity in the generated test certificate.
	client, err := tls.DialWithDialer(&net.Dialer{Timeout: time.Second}, "tcp", listener.Addr().String(), clientConfig)
	require.NoError(t, err)
	defer client.Close()

	var probe *streamWriteProbe
	select {
	case probe = <-probes:
	case <-time.After(time.Second):
		t.Fatal("TLS listener did not record the accepted connection")
	}
	transport := ua.TransportLayer()
	conn, err := transport.GetConnection("tls", client.LocalAddr().String())
	require.NoError(t, err)
	defer conn.TryClose()

	requireWriteFailureRetiresStream(t, transport, "tls", client, conn, probe)

	require.NoError(t, rawListener.Close())
	select {
	case err := <-served:
		require.ErrorIs(t, err, net.ErrClosed)
	case <-time.After(time.Second):
		t.Fatal("TLS listener did not stop")
	}
}

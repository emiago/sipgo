package sipgo

import (
	"context"
	"crypto/tls"
	"net"
	"testing"
	"time"

	"github.com/emiago/sipgo/sip"
	"github.com/gobwas/ws"
	"github.com/stretchr/testify/require"
)

func TestServeWebSocketAbortsConnectionOnWriteFailure(t *testing.T) {
	for _, network := range []string{"ws", "wss"} {
		t.Run(network, func(t *testing.T) {
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			require.NoError(t, err)
			defer listener.Close()
			probes := make(chan *streamWriteProbe, 1)
			probed := &streamWriteListener{Listener: listener, probes: probes}

			ua, err := NewUA(WithUserAgentTransportLayerOptions(sip.WithTransportLayerTransports(sip.TransportsConfig{
				WS:  &sip.TransportWS{WriteTimeout: time.Second},
				WSS: &sip.TransportWSS{TransportWS: &sip.TransportWS{WriteTimeout: time.Second}},
			})))
			require.NoError(t, err)
			defer ua.Close()
			server, err := NewServer(ua)
			require.NoError(t, err)
			serve := server.ServeWS
			var acceptor net.Listener = probed
			dialer := ws.Dialer{Protocols: []string{"sip"}}
			if network == "wss" {
				serverConfig := testServerTlsConfig(t)
				// Keep TLS 1.3 session tickets out of the write counters.
				serverConfig.SessionTicketsDisabled = true
				acceptor = tls.NewListener(probed, serverConfig)
				serve = server.ServeWSS
				dialer.TLSConfig = testClientTlsConfig(t)
				dialer.TLSConfig.ServerName = "127.1.1.100"
			}
			served := make(chan error, 1)
			go func() { served <- serve(acceptor) }()

			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			client, reader, _, err := dialer.Dial(ctx, network+"://"+listener.Addr().String())
			require.NoError(t, err)
			defer client.Close()
			if reader != nil {
				defer ws.PutReader(reader)
			}

			var probe *streamWriteProbe
			select {
			case probe = <-probes:
			case <-ctx.Done():
				t.Fatal("server accepted no connection")
			}
			transport := ua.TransportLayer()
			remote := client.LocalAddr().String()
			var stream sip.Connection
			require.Eventually(t, func() bool {
				stream, _ = transport.GetConnection(network, remote)
				return stream != nil
			}, time.Second, time.Millisecond)
			defer stream.TryClose()

			requireWriteFailureRetiresStream(t, transport, network, client, stream, probe)

			require.NoError(t, listener.Close())
			select {
			case err := <-served:
				require.ErrorIs(t, err, net.ErrClosed)
			case <-time.After(time.Second):
				t.Fatal("WebSocket listener did not stop")
			}
		})
	}
}

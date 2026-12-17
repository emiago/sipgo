package sip

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestTransportLayerTLSServerName(t *testing.T) {
	for _, tc := range []struct {
		name, host, configuredName, selectedName, wantName string
		method                                             RequestMethod
		route, reuse, wantSelector                         bool
	}{
		{name: "IP Contact BYE", host: "127.0.0.1", method: BYE, selectedName: "carrier.example", wantName: "carrier.example", wantSelector: true},
		{name: "IP Route ACK", host: "127.0.0.1", method: ACK, route: true, selectedName: "carrier.example", wantName: "carrier.example", wantSelector: true},
		{name: "explicit config wins", host: "127.0.0.1", method: BYE, configuredName: "configured.example", selectedName: "other.example", wantName: "configured.example", wantSelector: true},
		{name: "hostname wins", host: "localhost", method: BYE, selectedName: "other.example", wantName: "localhost"},
		{name: "unconfigured IP keeps IP verification", host: "127.0.0.1", method: BYE, wantSelector: true},
		{name: "existing connection reuse is unchanged", host: "127.0.0.1", method: BYE, selectedName: "carrier.example", reuse: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			require.NoError(t, err)
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			serverDone := make(chan struct{})
			names := make(chan string, 1)
			go func() {
				defer close(serverDone)
				raw, err := listener.Accept()
				if err != nil {
					return
				}
				defer raw.Close()
				// Inspect the real ClientHello, then stop before certificate exchange.
				// No certificates or completed TLS sessions are needed for name selection.
				server := tls.Server(raw, &tls.Config{GetConfigForClient: func(info *tls.ClientHelloInfo) (*tls.Config, error) {
					names <- info.ServerName
					return nil, errors.New("test stops after ClientHello")
				}})
				_ = server.HandshakeContext(ctx)
			}()
			t.Cleanup(func() {
				cancel()
				listener.Close()
				<-serverDone
			})
			selectorCalled := false
			config := &tls.Config{ServerName: tc.configuredName}
			layer := NewTransportLayer(net.DefaultResolver, NewParser(), config,
				WithTransportLayerTLSServerName(func(req *Request) string {
					selectorCalled = true
					require.Equal(t, tc.method, req.Method)
					return tc.selectedName
				}))
			t.Cleanup(func() { layer.Close() })
			port := listener.Addr().(*net.TCPAddr).Port
			req := NewRequest(tc.method, Uri{Host: tc.host, Port: port})
			if tc.route {
				req.Recipient.Host = "unused.example"
				params := NewParams()
				params.Add("lr", "")
				req.AppendHeader(&RouteHeader{Address: Uri{Host: tc.host, Port: port, UriParams: params}})
			}
			req.SetTransport("TLS")
			req.AppendHeader(&ViaHeader{ProtocolName: "SIP", ProtocolVersion: "2.0", Transport: "TLS", Host: "127.0.0.1", Port: 5061})
			if tc.reuse {
				conn := layer.tls.newConnection(newPoolCleanupStream(), 1)
				layer.tls.pool.Add(listener.Addr().String(), conn)
				got, err := layer.ClientRequestConnection(ctx, req)
				require.NoError(t, err)
				require.Same(t, conn, got)
				got.TryClose()
				require.False(t, selectorCalled)
				return
			}
			_, err = layer.ClientRequestConnection(ctx, req)
			require.ErrorContains(t, err, "TLS handshake error")
			require.Equal(t, tc.wantSelector, selectorCalled)
			select {
			case name := <-names:
				require.Equal(t, tc.wantName, name)
			case <-ctx.Done():
				t.Fatal("server did not receive ClientHello")
			}
			require.True(t, net.ParseIP("127.0.0.1").Equal(req.raddr.IP), "dial address must stay the IP")
			require.Equal(t, tc.configuredName, config.ServerName, "shared TLS config must not be mutated")
		})
	}
}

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

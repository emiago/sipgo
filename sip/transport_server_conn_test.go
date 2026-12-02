package sip

import (
	"context"
	"errors"
	"net"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestTransportLayerServerConnectionDialsSource(t *testing.T) {
	// Connection of request source is closed before response is sent.
	// New connection must go to source and never to address client put in Via.
	tests := []struct {
		name string
		via  string
	}{
		{name: "via host", via: "203.0.113.9:5070"},
		{name: "via received", via: "203.0.113.9:5070;received=10.0.0.1"},
		{name: "via hostname", via: "sip.example.invalid:5070"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tp := NewTransportLayer(net.DefaultResolver, NewParser(), nil)
			defer tp.Close()

			dialed := ""
			tp.tcp.DialerCreate = func(laddr net.Addr) net.Dialer {
				return net.Dialer{
					Control: func(network, address string, c syscall.RawConn) error {
						dialed = address
						return errors.New("no dial in test")
					},
				}
			}

			req := testCreateRequest(t, "OPTIONS", "sip:127.0.0.1:5060", "TCP", tc.via)
			req.SetTransport("TCP")
			req.SetSource("127.0.0.1:40000")

			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			_, err := tp.serverRequestConnection(ctx, req)
			require.Error(t, err)
			require.Equal(t, "127.0.0.1:5070", dialed)
		})
	}
}

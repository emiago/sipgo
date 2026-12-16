package sip

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestNon2xxAckCopiesOnlyTopVia(t *testing.T) {
	invite, _, _ := testCreateInvite(t, "sip:bob@example.net", "UDP", "proxy.example.net:5060")
	invite.AppendHeader(NewHeader("Via", "SIP/2.0/UDP upstream.example.net:5060;branch=z9hG4bK-upstream"))
	response := NewResponseFromRequest(invite, StatusProxyAuthRequired, "Proxy Authentication Required", nil)

	ack := newAckRequestNon2xx(invite, response, nil)

	vias := ack.GetHeaders("Via")
	require.Len(t, vias, 1)
	require.Equal(t, invite.Via().Value(), vias[0].Value())
}

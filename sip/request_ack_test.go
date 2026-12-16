package sip

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// TestNewAckRequestNon2xxKeepsOnlyTopVia covers #419: RFC 3261 section
// 17.1.1.3 requires the ACK for a non-2xx response to carry exactly one Via,
// the top Via of the original INVITE. CopyHeaders copied every Via the INVITE
// had, so a proxied INVITE with several hops produced an ACK with all of them.
func TestNewAckRequestNon2xxKeepsOnlyTopVia(t *testing.T) {
	raw := "INVITE sip:bob@example.net SIP/2.0\r\n" +
		"Via: SIP/2.0/UDP proxy.example.net:5060;branch=z9hG4bK-proxy\r\n" +
		"Via: SIP/2.0/UDP upstream.example.net:5060;branch=z9hG4bK-upstream\r\n" +
		"Via: SIP/2.0/UDP ua.example.net:5060;branch=z9hG4bK-ua\r\n" +
		"From: <sip:alice@example.com>;tag=from1\r\n" +
		"To: <sip:bob@example.net>\r\n" +
		"Call-ID: ack-via-test\r\n" +
		"CSeq: 1 INVITE\r\n" +
		"Contact: <sip:alice@example.com>\r\n" +
		"Content-Length: 0\r\n\r\n"

	msg, err := ParseMessage([]byte(raw))
	require.NoError(t, err)
	invite := msg.(*Request)
	res := NewResponseFromRequest(invite, 407, "Proxy Authentication Required", nil)

	ack := newAckRequestNon2xx(invite, res, nil)

	vias := ack.GetHeaders("Via")
	require.Len(t, vias, 1, "the ACK must carry exactly the top Via")
	top := invite.Via()
	got, ok := vias[0].(*ViaHeader)
	require.True(t, ok)
	require.Equal(t, top.Host, got.Host)
	require.Equal(t, top.Port, got.Port)
	topBranch, _ := top.Params.Get("branch")
	gotBranch, _ := got.Params.Get("branch")
	require.Equal(t, topBranch, gotBranch, "the top Via's branch must be kept")
	require.Equal(t, "z9hG4bK-proxy", gotBranch)
}

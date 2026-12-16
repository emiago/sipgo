package sip

import (
	"bytes"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestParseFailureLogsNoPayload covers #340: a malformed message must not put
// its raw payload into the Error log (an unparseable REGISTER still carries its
// Authorization header). The failure is logged at Debug with the source and a
// byte count instead.
func TestParseFailureLogsNoPayload(t *testing.T) {
	bad := []byte("REGISTER sip:example.com SIP/2.0\r\n" +
		"Authorization: Digest secret-value\r\n" +
		"Content-Length: notanumber\r\n\r\n")

	newLogger := func() (*slog.Logger, *bytes.Buffer) {
		var buf bytes.Buffer
		h := slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})
		return slog.New(h), &buf
	}

	t.Run("tcp", func(t *testing.T) {
		tr := &TransportTCP{}
		tr.init(NewParser())
		log, buf := newLogger()
		tr.log = log

		par := tr.parser.NewSIPStream()
		err := tr.parseStream(par, bad, "peer.example:5060", func(Message) {})
		require.Error(t, err)
		out := buf.String()
		require.Contains(t, out, "failed to parse")
		require.Contains(t, out, "level=DEBUG")
		require.Contains(t, out, "src=peer.example:5060")
		require.NotContains(t, out, "secret-value")
		require.NotContains(t, out, "Authorization")
	})

	t.Run("udp", func(t *testing.T) {
		tr := &TransportUDP{}
		tr.init(NewParser())
		log, buf := newLogger()
		tr.log = log

		tr.parseAndHandle(bad, "peer.example:5060", func(Message) {})
		out := buf.String()
		require.Contains(t, out, "failed to parse")
		require.Contains(t, out, "level=DEBUG")
		require.Contains(t, out, "src=peer.example:5060")
		require.NotContains(t, out, "secret-value")
		require.NotContains(t, out, "Authorization")
	})
}

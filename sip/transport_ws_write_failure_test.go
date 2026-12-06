package sip

import (
	"context"
	"io"
	"net"
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/gobwas/ws"
	"github.com/stretchr/testify/require"
)

type shortFrameSocket struct {
	net.Conn
	shortAt int
	writes  int
}

func (c *shortFrameSocket) Write(b []byte) (int, error) {
	c.writes++
	if c.writes == c.shortAt {
		return len(b) - 1, os.ErrDeadlineExceeded
	}
	return len(b), nil
}

func TestWSShortFrameWriteAbortsConnection(t *testing.T) {
	payload := []byte("test")
	for _, test := range []struct {
		name    string
		shortAt int
		want    int
	}{
		{"header", 1, 0},
		{"payload", 2, len(payload) - 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			local, peer := net.Pipe()
			defer local.Close()
			defer peer.Close()

			socket := &shortFrameSocket{Conn: local, shortAt: test.shortAt}
			conn := (&TransportWS{}).newConnection(socket, 3, false)
			n, err := conn.Write(payload)
			require.ErrorIs(t, err, os.ErrDeadlineExceeded)
			require.Equal(t, test.want, n)
			msg := &wsMarshalProbe{}
			require.ErrorIs(t, conn.WriteMsg(msg), net.ErrClosed)
			require.False(t, msg.marshaled, "aborted connection serialized a SIP message")
			require.Equal(t, test.shortAt, socket.writes)
			require.NoError(t, conn.Close())
			ref, err := conn.TryClose()
			require.NoError(t, err)
			require.Zero(t, ref)
			require.Zero(t, conn.Ref(0))
		})
	}
}

type wsMarshalProbe struct {
	Message
	marshaled bool
}

func (m *wsMarshalProbe) StringWrite(io.StringWriter) {
	m.marshaled = true
}

type wsDeadlineTracer struct {
	onWrite func()
}

func (t wsDeadlineTracer) SIPTraceRead(string, string, string, []byte) {}

func (t wsDeadlineTracer) SIPTraceWrite(string, string, string, []byte) {
	t.onWrite()
}

func TestWSTraceRunsBeforeSocketDeadline(t *testing.T) {
	const child = "SIPGO_TEST_WS_TRACE"
	if os.Getenv(child) == "" {
		// The trace configuration is global. Isolate it from transport goroutines
		// that other tests may still be shutting down.
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestWSTraceRunsBeforeSocketDeadline$")
		cmd.Env = []string{child + "=1", "GORACE=atexit_sleep_ms=0"}
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s", out)
		return
	}

	local, peer := net.Pipe()
	defer local.Close()
	defer peer.Close()
	probe := &activeWriteProbe{Conn: local, started: make(chan struct{})}
	traced := false
	SIPDebug = true
	SIPDebugTracer(wsDeadlineTracer{onWrite: func() {
		require.Zero(t, probe.deadlines.Load(), "socket deadline was set before tracing")
		traced = true
	}})

	require.NoError(t, peer.SetReadDeadline(time.Now().Add(time.Second)))
	received := make(chan ws.Frame, 1)
	go func() {
		frame, err := ws.ReadFrame(peer)
		if err == nil {
			received <- frame
		}
	}()
	conn := (&TransportWS{WriteTimeout: time.Second}).newConnection(probe, 1, false)
	_, err := conn.Write([]byte("first"))
	require.NoError(t, err)
	require.True(t, traced)
	require.EqualValues(t, 1, probe.deadlines.Load())
	select {
	case frame := <-received:
		require.Equal(t, "first", string(frame.Payload))
	case <-time.After(time.Second):
		t.Fatal("peer did not receive the frame")
	}
}

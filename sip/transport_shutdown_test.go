package sip

import (
	"errors"
	"net"
	"sync"
	"sync/atomic"
	"testing"
)

type shutdownSocket struct {
	*net.UDPConn
	closes atomic.Int32
	err    error
}

func (*shutdownSocket) LocalAddr() net.Addr  { return &net.UDPAddr{Port: 5060} }
func (*shutdownSocket) RemoteAddr() net.Addr { return &net.UDPAddr{Port: 5061} }
func (s *shutdownSocket) Close() error       { s.closes.Add(1); return s.err }

func TestConnectionConcurrentShutdown(t *testing.T) {
	for _, network := range []string{"udp", "tcp", "tls", "ws", "wss"} {
		t.Run(network, func(t *testing.T) {
			pool := NewTransportLayer(nil, NewParser(), nil).Pool(network)
			sock := new(shutdownSocket)
			var c Connection
			switch network {
			case "udp":
				c = &UDPConnection{PacketConn: sock}
			case "tcp", "tls":
				c = &TCPConnection{Conn: sock}
			case "ws", "wss":
				c = &WSConnection{Conn: sock}
			}
			pool.Add("peer", c)
			c.Ref(32)
			var wg sync.WaitGroup
			wg.Go(func() {
				if err := pool.Clear(); err != nil {
					t.Error(err)
				}
			})
			wg.Go(func() {
				if err := pool.CloseAndDelete(c, "peer"); err != nil {
					t.Error(err)
				}
			})
			for range 32 {
				wg.Go(func() {
					if ref, err := c.TryClose(); err != nil || ref < 0 {
						t.Errorf("release ref=%d err=%v", ref, err)
					}
				})
			}
			wg.Wait()
			if sock.closes.Load() != 1 || c.Ref(0) != 0 || c.Ref(1) != 0 {
				t.Fatal("socket was not retired exactly once")
			}
			next := &UDPConnection{PacketConn: new(shutdownSocket)}
			pool.Add("peer", next)
			pool.Add("peer", c)
			if err := pool.CloseAndDelete(c, "peer"); err != nil || pool.Get("peer") != next {
				t.Fatalf("late cleanup lost successor: %v", err)
			}
		})
	}
}

func TestConnectionSocketOwnership(t *testing.T) {
	pool := NewTransportLayer(nil, NewParser(), nil).Pool("udp")
	sock := new(shutdownSocket)
	listener := &UDPConnection{PacketConn: sock, Listener: true}
	pool.Add("listener", listener)
	if err := pool.Clear(); err != nil || sock.closes.Load() != 0 {
		t.Fatalf("listener belongs to caller: %v", err)
	}
	sock.err = errors.New("socket close failed")
	c := &UDPConnection{PacketConn: sock}
	pool.Add("peer", c)
	if err := pool.CloseAndDelete(c, "peer"); !errors.Is(err, sock.err) {
		t.Fatalf("lost close error: %v", err)
	}
}

// Simulate the interval between a forced close and deferred reader cleanup.
func TestPoolRejectsClosedConnection(t *testing.T) {
	pool := newConnectionPool()
	socket := new(shutdownSocket)
	c := &TCPConnection{Conn: socket}
	pool.Add("peer", c)
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	if stale := pool.Get("peer"); stale != nil {
		t.Error("pool returned a closed connection")
		_, _ = stale.TryClose()
	}
	if err := pool.CloseAndDelete(c, "peer"); err != nil {
		t.Fatal(err)
	}
	if refs := c.Ref(0); refs != 0 {
		t.Errorf("refs = %d, want 0", refs)
	}
	if n := socket.closes.Load(); n != 1 {
		t.Errorf("socket closed %d times, want 1", n)
	}
}

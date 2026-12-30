package sip

import (
	"fmt"
	"net"
	"runtime"
	"strings"
	"sync"
	"testing"
)

type udpLifecycleAddr string

func (a udpLifecycleAddr) Network() string { return "udp" }
func (a udpLifecycleAddr) String() string  { return string(a) }

type udpLifecyclePacketConn struct {
	net.PacketConn
	read func([]byte) (int, net.Addr, error)
}

func (c *udpLifecyclePacketConn) LocalAddr() net.Addr {
	return &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: 5060}
}

func (c *udpLifecyclePacketConn) ReadFrom(b []byte) (int, net.Addr, error) {
	return c.read(b)
}

func (c *udpLifecyclePacketConn) Close() error { return nil }

// TestUDPSourceChurnReleasesMemory verifies that evicting peer addresses from
// the UDP connection pool allows source strings to be garbage-collected while
// the listener remains active.
func TestUDPSourceChurnReleasesMemory(t *testing.T) {
	layer := NewTransportLayer(net.DefaultResolver, NewParser(), nil)
	defer layer.Close()
	pool := layer.udp.pool
	const peers = 8192
	const sourcePadding = 2048
	const retainedAllowance = 4 << 20 // ~16 MiB if all historical sources were retained

	drained, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	readCount := 0
	packet := testRawOptions("source-churn")
	socket := &udpLifecyclePacketConn{read: func(b []byte) (int, net.Addr, error) {
		if readCount == peers {
			close(drained)
			<-release
			return 0, nil, net.ErrClosed
		}
		readCount++
		addr := udpLifecycleAddr(fmt.Sprintf("%d-%s:5060", readCount, strings.Repeat("x", sourcePadding)))
		return copy(b, packet), addr, nil
	}}
	t.Cleanup(func() {
		releaseOnce.Do(func() { close(release) })
		<-done
	})

	runtime.GC()
	var before runtime.MemStats
	runtime.ReadMemStats(&before)

	go func() {
		defer close(done)
		_ = layer.udp.Serve(socket, func(msg Message) {
			pool.Delete(msg.Source())
		})
	}()

	<-drained
	if got := pool.Size(); got != 1 {
		t.Fatalf("expected only listener address to remain in pool, got %d", got)
	}

	runtime.GC()
	var after runtime.MemStats
	runtime.ReadMemStats(&after)
	if after.HeapAlloc > before.HeapAlloc+retainedAllowance {
		t.Fatalf("listener retained evicted peer sources: heap growth=%d, allowance=%d",
			after.HeapAlloc-before.HeapAlloc, retainedAllowance)
	}
	releaseOnce.Do(func() { close(release) })
}

// TestUDPListenerRebindsEvictedLastSource verifies that when the most recently
// seen peer address is evicted from the pool, a subsequent packet from that same
// peer re-registers the listener connection in the pool.
func TestUDPListenerRebindsEvictedLastSource(t *testing.T) {
	layer := NewTransportLayer(net.DefaultResolver, NewParser(), nil)
	defer layer.Close()
	pool := layer.udp.pool

	const peer = "127.0.0.2:5061"
	packets := 0
	socket := &udpLifecyclePacketConn{read: func(b []byte) (int, net.Addr, error) {
		if packets >= 2 {
			return 0, nil, net.ErrClosed
		}
		packets++
		return copy(b, testRawOptions(fmt.Sprintf("rebind-%d", packets))), udpLifecycleAddr(peer), nil
	}}
	conn := &UDPConnection{PacketConn: socket, Listener: true, refcount: 1}
	local := socket.LocalAddr().String()
	pool.Add(local, conn)

	seen := 0
	layer.udp.readListenerConnection(conn, local, func(msg Message) {
		seen++
		if got := pool.getUnref(peer); got != conn {
			t.Fatalf("packet %d: expected peer %s bound to listener, got %v", seen, peer, got)
		}
		if seen == 1 {
			pool.Delete(peer)
			if pool.getUnref(peer) != nil {
				t.Fatalf("expected peer %s to be evicted from pool", peer)
			}
		}
	})
	if seen != 2 {
		t.Fatalf("expected 2 packets handled, got %d", seen)
	}
}

// TestUDPListenerCleanupPreservesReplacement verifies that when a UDP listener
// exits, it removes only pool entries still referencing itself and leaves entries
// taken over by a replacement connection intact.
func TestUDPListenerCleanupPreservesReplacement(t *testing.T) {
	for _, replace := range []bool{false, true} {
		t.Run(fmt.Sprintf("replacement=%v", replace), func(t *testing.T) {
			layer := NewTransportLayer(net.DefaultResolver, NewParser(), nil)
			defer layer.Close()
			pool := layer.udp.pool
			read := false
			socket := &udpLifecyclePacketConn{read: func(b []byte) (int, net.Addr, error) {
				if read {
					return 0, nil, net.ErrClosed
				}
				read = true
				return copy(b, testRawOptions("listener-cleanup")), udpLifecycleAddr("127.0.0.2:5061"), nil
			}}
			old := &UDPConnection{PacketConn: socket, Listener: true, refcount: 1}
			next := &UDPConnection{PacketConn: socket, Listener: true, refcount: 1}
			local, peer := socket.LocalAddr().String(), "127.0.0.2:5061"
			pool.Add(local, old)
			pool.Add("old-alias", old)
			layer.udp.readListenerConnection(old, local, func(Message) {
				if pool.getUnref(peer) != old {
					t.Fatal("expected peer source to bind to active listener")
				}
				if replace {
					pool.Add(local, next)
					pool.Add(peer, next)
				}
			})
			if pool.getUnref("old-alias") != nil {
				t.Fatal("expected stale listener alias to be removed")
			}
			if replace {
				if pool.getUnref(local) != next || pool.getUnref(peer) != next {
					t.Fatal("cleanup removed entries owned by replacement connection")
				}
			} else if pool.Size() != 0 {
				t.Fatalf("expected empty pool after listener exit, got %d", pool.Size())
			}
		})
	}
}

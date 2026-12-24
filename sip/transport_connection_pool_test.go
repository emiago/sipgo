package sip

import (
	"fmt"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/emiago/sipgo/fakes"
	"github.com/stretchr/testify/require"
)

func TestConnectionPool(t *testing.T) {
	pool := newConnectionPool()

	fakeConn := &fakes.TCPConn{
		LAddr:  net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 5060},
		RAddr:  net.TCPAddr{IP: net.ParseIP("127.0.0.2"), Port: 5060},
		Reader: nil,
		Writer: nil,
	}
	conn := &TCPConnection{Conn: fakeConn}

	pool.Add(fakeConn.RAddr.String(), conn)

	c := pool.Get(fakeConn.RAddr.String())
	if c != conn {
		t.Fatal("Not found connection")
	}
}

type poolBorrowGate struct {
	*TCPConnection
	borrowed chan struct{}
	resume   chan struct{}
}

func (c *poolBorrowGate) Ref(delta int) int {
	refs := c.TCPConnection.Ref(delta)
	if delta == 1 {
		c.borrowed <- struct{}{}
		<-c.resume
	}
	return refs
}

func TestConnectionPoolRetirementDuringBorrow(t *testing.T) {
	for _, test := range []struct {
		name    string
		borrows int
		shared  bool
		replace bool
	}{
		{name: "get", borrows: 1},
		{name: "get replacement", borrows: 1, replace: true},
		{name: "singleflight", borrows: 4, shared: true, replace: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			pool := newConnectionPool()
			old := &poolBorrowGate{
				TCPConnection: poolTestConnection(),
				borrowed:      make(chan struct{}, test.borrows),
				resume:        make(chan struct{}),
			}
			resume := sync.OnceFunc(func() { close(old.resume) })
			defer resume()
			raddr := Addr{IP: net.IPv4(127, 0, 0, 2), Port: 5060}
			key := raddr.String()
			old.TCPConnection.Ref(1)
			pool.Add(key, old)

			next := poolTestConnection()
			next.Ref(2) // caller and reader
			dials := 0
			dial := func() (Connection, error) {
				dials++
				return next, nil
			}
			type result struct {
				conn Connection
				err  error
			}
			results := make(chan result, test.borrows)
			for range test.borrows {
				go func() {
					if !test.shared {
						results <- result{conn: pool.Get(key)}
						return
					}
					conn, err := pool.addSingleflight(raddr, Addr{}, true, false, dial)
					results <- result{conn: conn, err: err}
				}()
			}
			for range test.borrows {
				select {
				case <-old.borrowed:
				case <-time.After(time.Second):
					t.Fatal("borrow did not acquire a reference")
				}
			}
			old.writeAborted.Store(true)
			if !test.shared && test.replace {
				_, err := next.TryClose() // only the reader owns the installed connection
				require.NoError(t, err)
				pool.Add(key, next)
			}
			resume()

			for range test.borrows {
				select {
				case got := <-results:
					require.NoError(t, got.err)
					if !test.replace {
						require.Nil(t, got.conn, "a retired connection must be a pool miss")
					} else {
						require.Same(t, next, got.conn, "retry must acquire the replacement")
						_, err := got.conn.TryClose()
						require.NoError(t, err)
					}
				case <-time.After(time.Second):
					t.Fatal("borrow did not finish")
				}
			}
			require.Equal(t, 1, old.Ref(0), "rejected borrows must return their references")
			if test.replace {
				if test.shared {
					require.Equal(t, 1, dials)
				}
				require.Equal(t, 1, next.Ref(0), "the reader retains its reference")
				require.NoError(t, pool.CloseAndDelete(old, key))
				require.Same(t, next, pool.getUnref(key), "late cleanup must preserve the replacement")
			}
		})
	}
}

func TestConnectionPoolRetirementRetryIsBounded(t *testing.T) {
	pool := newConnectionPool()
	raddr := Addr{IP: net.IPv4(127, 0, 0, 2), Port: 5060}
	var dialed []*TCPConnection
	conn, err := pool.addSingleflight(raddr, Addr{}, true, false, func() (Connection, error) {
		c := poolTestConnection()
		c.Ref(2) // caller and reader
		c.writeAborted.Store(true)
		dialed = append(dialed, c)
		return c, nil
	})
	require.Nil(t, conn)
	require.ErrorIs(t, err, net.ErrClosed)
	require.Len(t, dialed, 2)
	for _, c := range dialed {
		require.Equal(t, 1, c.Ref(0), "the reader retains its reference")
	}
}

func TestConnectionPoolRetiredDialKeepsCurrentEntry(t *testing.T) {
	for _, reuse := range []bool{false, true} {
		t.Run(fmt.Sprintf("reuse=%t", reuse), func(t *testing.T) {
			pool := newConnectionPool()
			raddr := Addr{IP: net.IPv4(127, 0, 0, 2), Port: 5060}
			key := raddr.String()
			aborted := poolTestConnection()
			aborted.Ref(2) // caller and reader
			aborted.writeAborted.Store(true)
			next := poolTestConnection()
			next.Ref(2)
			dials := 0

			conn, err := pool.addSingleflight(raddr, Addr{}, reuse, false, func() (Connection, error) {
				dials++
				if dials == 1 {
					// Another connection was published while this dial ran.
					pool.Add(key, next)
					return aborted, nil
				}
				require.Same(t, next, pool.getUnref(key))
				return nil, net.ErrClosed
			})
			if reuse {
				require.NoError(t, err)
				require.Same(t, next, conn)
				require.Equal(t, 1, dials)
				_, _ = conn.TryClose()
			} else {
				require.ErrorIs(t, err, net.ErrClosed)
				require.Nil(t, conn)
				require.Equal(t, 2, dials)
			}
			require.Same(t, next, pool.getUnref(key))
			require.Equal(t, 1, aborted.Ref(0))
		})
	}
}

func TestTransportLayerPool(t *testing.T) {
	layer := NewTransportLayer(nil, NewParser(), nil)
	conn := poolTestConnection()
	layer.tcp.pool.Add("local", conn)
	layer.tcp.pool.Add("remote", conn)
	layer.udp.pool.Add("udp", &UDPConnection{})

	tcpPool := layer.Pool("TCP")
	if tcpPool != layer.tcp.pool {
		t.Fatal("TCP pool is not the live transport pool")
	}
	if got := tcpPool.Size(); got != 2 {
		t.Fatalf("TCP address entries: got %d, want 2", got)
	}
	if layer.Pool("udp") != layer.udp.pool {
		t.Fatal("UDP pool is not the live transport pool")
	}
	if got := layer.Pool("udp").Size(); got != 1 {
		t.Fatalf("UDP count: got %d, want 1", got)
	}
	for _, item := range []struct {
		network string
		pool    *ConnectionPool
	}{
		{"tls", layer.tls.pool},
		{"ws", layer.ws.pool},
		{"wss", layer.wss.pool},
	} {
		if got := layer.Pool(item.network); got != item.pool {
			t.Fatalf("%s did not return its live pool", item.network)
		}
		if got := item.pool.Size(); got != 0 {
			t.Fatalf("%s count: got %d, want 0", item.network, got)
		}
	}
	if got := layer.Pool("invalid"); got != nil {
		t.Fatalf("unsupported network returned a pool: %v", got)
	}

	layer.tcp.pool.Add("later", poolTestConnection())
	if got := tcpPool.Size(); got != 3 {
		t.Fatalf("live TCP pool has %d address entries, want 3", got)
	}
}

func TestConnectionPoolSizeDuringConnectionCreation(t *testing.T) {
	pool := newConnectionPool()
	const connections = 32
	done := make(chan struct{})
	var reader sync.WaitGroup
	reader.Add(1)
	go func() {
		defer reader.Done()
		for {
			select {
			case <-done:
				return
			default:
				pool.Size()
			}
		}
	}()

	var writers sync.WaitGroup
	for i := range connections {
		writers.Add(1)
		go func() {
			defer writers.Done()
			_, err := pool.addSingleflight(
				Addr{IP: net.ParseIP("127.0.0.2"), Port: 5000 + i},
				Addr{}, false, false,
				func() (Connection, error) { return poolTestConnection(), nil },
			)
			if err != nil {
				t.Errorf("create pooled connection: %v", err)
			}
		}()
	}
	writers.Wait()
	close(done)
	reader.Wait()

	if got := pool.Size(); got != connections {
		t.Fatalf("got %d address entries, want %d", got, connections)
	}
}

func poolTestConnection() *TCPConnection {
	return &TCPConnection{Conn: &fakes.TCPConn{
		LAddr: net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 5060},
		RAddr: net.TCPAddr{IP: net.ParseIP("127.0.0.2"), Port: 5060},
	}}
}

func BenchmarkConnectionPool(b *testing.B) {
	pool := newConnectionPool()

	for i := 0; i < b.N; i++ {
		conn := &TCPConnection{Conn: &fakes.TCPConn{
			LAddr:  net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 5060},
			RAddr:  net.TCPAddr{IP: net.ParseIP("127.0.0.2"), Port: 5060},
			Reader: nil,
			Writer: nil,
		}}
		a := &net.TCPAddr{
			IP:   net.IPv4('1', '2', '3', byte(i)),
			Port: 1000,
		}
		pool.Add(a.String(), conn)
		c := pool.Get(a.String())
		if c != conn {
			b.Fatal("mismatched function")
		}
	}
}

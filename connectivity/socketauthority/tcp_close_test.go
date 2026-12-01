package socketauthority

import (
	"errors"
	"io"
	"net"
	"net/netip"
	"sync"
	"testing"
	"time"
)

const tcpCloseTestTimeout = 5 * time.Second

type readSignalListener struct {
	net.Listener
	reading chan struct{}
}

func (l readSignalListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return &readSignalConn{Conn: conn, reading: l.reading}, nil
}

type readSignalConn struct {
	net.Conn
	reading chan struct{}
	once    sync.Once
}

func (c *readSignalConn) Read(p []byte) (int, error) {
	c.once.Do(func() {
		select {
		case c.reading <- struct{}{}:
		default:
		}
	})
	return c.Conn.Read(p)
}

// A peer may open its ICE-TCP connection well before its first connectivity
// check. Closing the path must not wait for that check or its 30-second timeout.
func TestTCPPathCloseDoesNotWaitForPendingFirstBinding(t *testing.T) {
	reading := make(chan struct{}, 1)
	authority := New(Config{UDPCapacity: 2, TCPCapacity: 2, ListenTCP: func(network, address string) (net.Listener, error) {
		listener, err := net.Listen(network, address)
		if err != nil {
			return nil, err
		}
		return readSignalListener{Listener: listener, reading: reading}, nil
	}})
	defer authority.Close()
	lease, err := authority.Acquire([16]byte{1}, 1, [16]byte{1}, []netip.Addr{netip.MustParseAddr("127.0.0.1")})
	if err != nil {
		t.Fatal(err)
	}
	if err = lease.PrepareTCP(); err != nil {
		t.Fatal(err)
	}
	peer, err := net.Dial("tcp", lease.TCPEndpoints()[0].String())
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()
	// Wait until Pion's handleConn enters its first-binding read so Close must
	// unblock a tracked in-flight connection rather than racing with Accept.
	select {
	case <-reading:
	case <-time.After(tcpCloseTestTimeout):
		t.Fatal("mux never started reading the accepted peer connection")
	}
	closed := make(chan error, 1)
	go func() { closed <- lease.Close() }()
	select {
	case err = <-closed:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(tcpCloseTestTimeout):
		t.Fatal("path close waited for a pending peer's first STUN binding")
	}
	_ = peer.SetReadDeadline(time.Now().Add(tcpCloseTestTimeout))
	if _, err = peer.Read(make([]byte, 1)); err == nil {
		t.Fatal("pending peer connection stayed open after the path closed")
	} else if timeout, ok := err.(net.Error); ok && timeout.Timeout() {
		t.Fatal("pending peer connection stayed open after the path closed")
	}
	authority.mu.Lock()
	remaining := authority.tcpCount
	authority.mu.Unlock()
	if remaining != 0 {
		t.Fatalf("tcpCount after close = %d, want 0", remaining)
	}
}

func TestTrackedListenerForgetsClosedConnectionsAndClosesIdempotently(t *testing.T) {
	inner, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	listener := trackAccepted(inner)
	defer listener.Close()
	peer, err := net.Dial("tcp", inner.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()
	conn, err := listener.Accept()
	if err != nil {
		t.Fatal(err)
	}
	if err = conn.Close(); err != nil {
		t.Fatal(err)
	}
	if err = conn.Close(); err != nil {
		t.Fatalf("second Close = %v, want nil", err)
	}
	listener.mu.Lock()
	tracked := len(listener.conns)
	listener.mu.Unlock()
	if tracked != 0 {
		t.Fatalf("tracked connections after close = %d, want 0", tracked)
	}
}

// lateAcceptListener models an inner Accept that returns a connection after
// the wrapper has already been closed.
type lateAcceptListener struct {
	net.Listener
	conn net.Conn
}

func (l lateAcceptListener) Accept() (net.Conn, error) { return l.conn, nil }
func (l lateAcceptListener) Close() error              { return nil }

func TestTrackedListenerClosesConnectionAcceptedAfterClose(t *testing.T) {
	local, remote := net.Pipe()
	defer remote.Close()
	listener := trackAccepted(lateAcceptListener{conn: local})
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	conn, err := listener.Accept()
	if conn != nil || !errors.Is(err, net.ErrClosed) {
		t.Fatalf("Accept after Close = (%v, %v), want (nil, net.ErrClosed)", conn, err)
	}
	_ = remote.SetReadDeadline(time.Now().Add(tcpCloseTestTimeout))
	if _, err = remote.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
		t.Fatalf("late connection was not closed: read error %v", err)
	}
	listener.mu.Lock()
	tracked := len(listener.conns)
	listener.mu.Unlock()
	if tracked != 0 {
		t.Fatalf("late connection was tracked: %d", tracked)
	}
}

package socketauthority

import (
	"errors"
	"io"
	"net"
	"net/netip"
	"testing"
	"time"
)

type acceptSignalListener struct {
	net.Listener
	accepted chan struct{}
}

func (l acceptSignalListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err == nil {
		l.accepted <- struct{}{}
	}
	return conn, err
}

// A peer may open its ICE-TCP connection well before its first connectivity
// check. Closing the path must not wait for that check or its 30-second timeout.
func TestTCPPathCloseDoesNotWaitForPendingFirstBinding(t *testing.T) {
	accepted := make(chan struct{}, 1)
	authority := New(Config{UDPCapacity: 2, TCPCapacity: 2, ListenTCP: func(network, address string) (net.Listener, error) {
		listener, err := net.Listen(network, address)
		return acceptSignalListener{Listener: listener, accepted: accepted}, err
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
	select {
	case <-accepted:
	case <-time.After(5 * time.Second):
		t.Fatal("listener never accepted the peer connection")
	}
	closed := make(chan error, 1)
	go func() { closed <- lease.Close() }()
	select {
	case err = <-closed:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("path close waited for a pending peer's first STUN binding")
	}
	_ = peer.SetReadDeadline(time.Now().Add(5 * time.Second))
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

func TestAcceptedListenerForgetsClosedConnectionsAndClosesIdempotently(t *testing.T) {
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

func TestAcceptedListenerClosesConnectionAcceptedAfterClose(t *testing.T) {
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
	_ = remote.SetReadDeadline(time.Now().Add(5 * time.Second))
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

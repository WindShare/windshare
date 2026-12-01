package socketauthority

import (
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

func TestAcceptedListenerForgetsClosedConnectionsAndRejectsLateAccepts(t *testing.T) {
	inner, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	listener := trackAccepted(inner)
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
	_ = conn.Close()
	listener.mu.Lock()
	tracked := len(listener.conns)
	listener.mu.Unlock()
	if tracked != 0 {
		t.Fatalf("tracked connections after close = %d, want 0", tracked)
	}
	if err = listener.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err = listener.Accept(); err == nil {
		t.Fatal("closed listener accepted a connection")
	}
}

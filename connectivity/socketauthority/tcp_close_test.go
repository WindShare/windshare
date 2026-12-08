package socketauthority

import (
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/netip"
	"sync"
	"testing"
	"time"

	"github.com/pion/stun/v4"
)

const (
	tcpCloseTestTimeout = 5 * time.Second
	tcpCloseFastBound   = 200 * time.Millisecond
)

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
	assertPeerClosed(t, peer)
	authority.mu.Lock()
	remaining := authority.tcpCount
	authority.mu.Unlock()
	if remaining != 0 {
		t.Fatalf("tcpCount after close = %d, want 0", remaining)
	}
}

type pauseHookPoint uint8

const (
	pauseAtDeadlineReset pauseHookPoint = iota + 1
	pauseBeforeMuxLock
)

type pausePostReadListener struct {
	net.Listener
	point          pauseHookPoint
	paused         chan struct{}
	resume         chan struct{}
	listenerClosed chan struct{}
	closeOnce      sync.Once
}

func (l *pausePostReadListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return &pausePostReadConn{
		Conn:   conn,
		point:  l.point,
		paused: l.paused,
		resume: l.resume,
	}, nil
}

func (l *pausePostReadListener) Close() error {
	err := l.Listener.Close()
	l.closeOnce.Do(func() { close(l.listenerClosed) })
	return err
}

type pausePostReadConn struct {
	net.Conn
	point     pauseHookPoint
	paused    chan struct{}
	resume    chan struct{}
	once      sync.Once
	seenReset bool
	mu        sync.Mutex
}

func (c *pausePostReadConn) SetReadDeadline(t time.Time) error {
	if t.IsZero() {
		if c.point == pauseAtDeadlineReset {
			c.once.Do(func() {
				close(c.paused)
				<-c.resume
			})
		}
		c.mu.Lock()
		c.seenReset = true
		c.mu.Unlock()
	}
	return c.Conn.SetReadDeadline(t)
}

func (c *pausePostReadConn) RemoteAddr() net.Addr {
	if c.point == pauseBeforeMuxLock {
		c.mu.Lock()
		ready := c.seenReset
		c.mu.Unlock()
		if ready {
			c.once.Do(func() {
				close(c.paused)
				<-c.resume
			})
		}
	}
	return c.Conn.RemoteAddr()
}

// Regression test for the post-first-read teardown race: handleConn has already
// read the peer's initial STUN Binding Request when lease.Close() tears down
// the mux. Even when handleConn resumes only after Close() has marked closed,
// closed the listener, and entered wg.Wait(), Close() must complete in
// milliseconds rather than creating a zombie packetConn for 30 seconds.
func TestTCPPathCloseDoesNotWaitForPostReadLateBinding(t *testing.T) {
	cases := []struct {
		name  string
		point pauseHookPoint
	}{
		{name: "paused_at_deadline_reset", point: pauseAtDeadlineReset},
		{name: "paused_before_mux_lock", point: pauseBeforeMuxLock},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			paused := make(chan struct{})
			resume := make(chan struct{})
			listenerClosed := make(chan struct{})
			authority := New(Config{
				UDPCapacity: 2,
				TCPCapacity: 2,
				ListenTCP: func(network, address string) (net.Listener, error) {
					ln, err := net.Listen(network, address)
					if err != nil {
						return nil, err
					}
					return &pausePostReadListener{
						Listener:       ln,
						point:          tc.point,
						paused:         paused,
						resume:         resume,
						listenerClosed: listenerClosed,
					}, nil
				},
			})
			defer authority.Close()
			lease, err := authority.Acquire([16]byte{1}, 1, [16]byte{1}, []netip.Addr{netip.MustParseAddr("127.0.0.1")})
			if err != nil {
				t.Fatal(err)
			}
			if err = lease.PrepareTCP(); err != nil {
				t.Fatal(err)
			}
			mux := lease.TCP().endpoints[0].mux
			pktConn, err := lease.TCP().GetConnByUfrag("raceufrag", false, net.IPv4(127, 0, 0, 1))
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = pktConn.Close() }()

			peer, err := net.Dial("tcp", lease.TCPEndpoints()[0].String())
			if err != nil {
				t.Fatal(err)
			}
			defer peer.Close()

			writeSTUNBindingFrame(t, peer, "raceufrag:remote")

			select {
			case <-paused:
			case <-time.After(tcpCloseTestTimeout):
				t.Fatal("handleConn never reached post-read pause hook")
			}

			startedClose := time.Now()
			closed := make(chan error, 1)
			go func() { closed <- lease.Close() }()

			select {
			case <-listenerClosed:
			case <-time.After(tcpCloseTestTimeout):
				close(resume)
				t.Fatal("lease.Close did not close listener")
			}
			close(resume)

			select {
			case err = <-closed:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(tcpCloseFastBound):
				t.Fatalf("lease.Close stalled for > %v after post-read late binding", tcpCloseFastBound)
			}
			if elapsed := time.Since(startedClose); elapsed > tcpCloseFastBound {
				t.Fatalf("lease.Close took %v, want <= %v", elapsed, tcpCloseFastBound)
			}

			assertPeerClosed(t, peer)
			mux.mu.Lock()
			pendingCount := len(mux.pending)
			connCount := len(mux.conns)
			activeSockets := mux.activeSockets
			mux.mu.Unlock()
			if pendingCount != 0 || connCount != 0 || activeSockets != 0 {
				t.Fatalf("mux retained state after Close: pending=%d conns=%d active=%d", pendingCount, connCount, activeSockets)
			}
			authority.mu.Lock()
			remaining := authority.tcpCount
			authority.mu.Unlock()
			if remaining != 0 {
				t.Fatalf("tcpCount after close = %d, want 0", remaining)
			}
		})
	}
}

// lateAcceptListener blocks Accept until Close runs, then returns one late
// connection before returning net.ErrClosed to exercise acceptLoop's closed
// check under mux.mu.
type lateAcceptListener struct {
	addr    *net.TCPAddr
	conn    net.Conn
	release chan struct{}
	once    sync.Once
	mu      sync.Mutex
	served  bool
}

func (l *lateAcceptListener) Accept() (net.Conn, error) {
	<-l.release
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.served {
		return nil, net.ErrClosed
	}
	l.served = true
	return l.conn, nil
}

func (l *lateAcceptListener) Close() error {
	l.once.Do(func() { close(l.release) })
	return nil
}

func (l *lateAcceptListener) Addr() net.Addr { return l.addr }

func TestPassiveTCPMuxClosesConnectionAcceptedAfterClose(t *testing.T) {
	local, remote := net.Pipe()
	defer remote.Close()
	ln := &lateAcceptListener{
		addr:    &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 41234},
		conn:    local,
		release: make(chan struct{}),
	}
	mux, err := newPassiveTCPMux(passiveTCPMuxConfig{listener: ln, localAddr: ln.addr})
	if err != nil {
		t.Fatal(err)
	}
	if err := mux.Close(); err != nil {
		t.Fatal(err)
	}
	_ = remote.SetReadDeadline(time.Now().Add(tcpCloseTestTimeout))
	if _, err := remote.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
		t.Fatalf("late accepted connection was not closed: read err=%v", err)
	}
	mux.mu.Lock()
	pending, conns := len(mux.pending), len(mux.conns)
	mux.mu.Unlock()
	if pending != 0 || conns != 0 {
		t.Fatalf("mux retained late connection: pending=%d conns=%d", pending, conns)
	}
}

func TestPassiveTCPMuxConcurrentCloseIsIdempotentAndJoins(t *testing.T) {
	paused := make(chan struct{})
	resume := make(chan struct{})
	listenerClosed := make(chan struct{})
	rawLn, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ln := &pausePostReadListener{
		Listener:       rawLn,
		point:          pauseBeforeMuxLock,
		paused:         paused,
		resume:         resume,
		listenerClosed: listenerClosed,
	}
	mux, err := newPassiveTCPMux(passiveTCPMuxConfig{listener: ln})
	if err != nil {
		t.Fatal(err)
	}
	pktConn, err := mux.GetConnByUfrag("concurrent", false, net.IPv4(127, 0, 0, 1))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pktConn.Close() }()
	peer, err := net.Dial("tcp", rawLn.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()
	writeSTUNBindingFrame(t, peer, "concurrent:remote")

	select {
	case <-paused:
	case <-time.After(tcpCloseTestTimeout):
		t.Fatal("handleConn did not pause")
	}

	const callers = 4
	results := make(chan error, callers)
	for range callers {
		go func() { results <- mux.Close() }()
	}
	select {
	case <-listenerClosed:
	case <-time.After(tcpCloseTestTimeout):
		close(resume)
		t.Fatal("listener was not closed")
	}
	// None of the Close callers may return before handleConn drains.
	select {
	case err := <-results:
		close(resume)
		t.Fatalf("Close returned before in-flight handleConn drained: %v", err)
	case <-time.After(20 * time.Millisecond):
	}

	close(resume)
	for range callers {
		select {
		case err := <-results:
			if err != nil {
				t.Fatalf("Close error: %v", err)
			}
		case <-time.After(tcpCloseFastBound):
			t.Fatal("concurrent Close did not complete promptly")
		}
	}
	if _, err := mux.GetConnByUfrag("concurrent", false, net.IPv4(127, 0, 0, 1)); !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("GetConnByUfrag after Close = %v, want io.ErrClosedPipe", err)
	}
}

func TestPassiveTCPMuxCloseDuringFirstPacketBackpressure(t *testing.T) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	mux, err := newPassiveTCPMux(passiveTCPMuxConfig{
		listener:          ln,
		readQueueCapacity: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	pktConn, err := mux.GetConnByUfrag("fullq", false, net.IPv4(127, 0, 0, 1))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pktConn.Close() }()
	peer, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()

	// Send first STUN binding plus two extra frames so serveConn blocks trying
	// to enqueue into the 1-slot recvCh while nobody is reading.
	writeSTUNBindingFrame(t, peer, "fullq:remote")
	writeRawFrame(t, peer, []byte("packet-2"))
	writeRawFrame(t, peer, []byte("packet-3"))

	// Wait until the peer socket is attached before closing.
	deadline := time.Now().Add(tcpCloseTestTimeout)
	for time.Now().Before(deadline) {
		mux.mu.Lock()
		n := mux.activeSockets
		mux.mu.Unlock()
		if n == 1 {
			break
		}
		time.Sleep(time.Millisecond)
	}

	closed := make(chan error, 1)
	go func() { closed <- mux.Close() }()
	select {
	case err := <-closed:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(tcpCloseFastBound):
		t.Fatal("mux.Close blocked on full recvCh")
	}
	assertPeerClosed(t, peer)
}

func writeSTUNBindingFrame(t *testing.T, conn net.Conn, username string) []byte {
	t.Helper()
	attrs := []stun.Setter{stun.TransactionID, stun.BindingRequest}
	if username != "" {
		attrs = append(attrs, stun.NewUsername(username))
	}
	msg := stun.MustBuild(attrs...)
	writeRawFrame(t, conn, msg.Raw)
	return msg.Raw
}

func writeRawFrame(t *testing.T, conn net.Conn, payload []byte) {
	t.Helper()
	frame := make([]byte, rfc4571HeaderBytes+len(payload))
	binary.BigEndian.PutUint16(frame[:rfc4571HeaderBytes], uint16(len(payload)))
	copy(frame[rfc4571HeaderBytes:], payload)
	if _, err := conn.Write(frame); err != nil {
		t.Fatalf("write RFC 4571 frame: %v", err)
	}
}

func assertPeerClosed(t *testing.T, peer net.Conn) {
	t.Helper()
	_ = peer.SetReadDeadline(time.Now().Add(tcpCloseTestTimeout))
	if _, err := peer.Read(make([]byte, 1)); err == nil {
		t.Fatal("peer connection stayed open after mux close")
	} else if netErr, ok := err.(net.Error); ok && netErr.Timeout() {
		t.Fatal("peer connection timed out instead of closing")
	}
}

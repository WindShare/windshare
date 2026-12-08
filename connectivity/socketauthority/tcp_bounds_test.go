package socketauthority

import (
	"bytes"
	"errors"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/pion/stun/v4"
)

type countingReadListener struct {
	net.Listener
	bytesRead *atomic.Int64
}

func (l *countingReadListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return &countingReadConn{Conn: conn, bytesRead: l.bytesRead}, nil
}

type countingReadConn struct {
	net.Conn
	bytesRead *atomic.Int64
}

func (c *countingReadConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	c.bytesRead.Add(int64(n))
	return n, err
}

func TestPassiveTCPMuxRejectsUnknownUfragWithoutReadingFollowupFrames(t *testing.T) {
	rawLn, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var bytesRead atomic.Int64
	ln := &countingReadListener{Listener: rawLn, bytesRead: &bytesRead}
	mux, err := newPassiveTCPMux(passiveTCPMuxConfig{listener: ln})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = mux.Close() }()

	peer, err := net.Dial("tcp", rawLn.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()

	// Pipeline a valid STUN Binding Request for an unregistered ufrag followed
	// by a full MTU frame. The mux must reject immediately without reading the
	// follow-up frame or creating any packetConn state.
	msg := stun.MustBuild(stun.TransactionID, stun.BindingRequest, stun.NewUsername("unknown:attacker"))
	var wire bytes.Buffer
	appendRFC4571(&wire, msg.Raw)
	appendRFC4571(&wire, bytes.Repeat([]byte("A"), tcpMuxReceiveMTU))
	if _, err := peer.Write(wire.Bytes()); err != nil {
		t.Fatalf("write pipelined frames: %v", err)
	}

	assertPeerClosed(t, peer)
	waitUntilPendingZero(t, mux)
	waitUntilActiveSockets(t, mux, 0)

	mux.mu.Lock()
	connCount := len(mux.conns)
	mux.mu.Unlock()
	if connCount != 0 {
		t.Fatalf("unknown ufrag created %d packetConns, want 0", connCount)
	}
	wantInitialBytes := int64(rfc4571HeaderBytes + len(msg.Raw))
	if got := bytesRead.Load(); got != wantInitialBytes {
		t.Fatalf("mux read %d bytes on rejected unknown ufrag, want exact initial frame %d", got, wantInitialBytes)
	}
}

func TestPassiveTCPMuxBoundsPendingHandshakes(t *testing.T) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	mux, err := newPassiveTCPMux(passiveTCPMuxConfig{
		listener:             ln,
		maxPendingHandshakes: 2,
		maxTotalSockets:      8,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = mux.Close() }()

	pktConn, err := mux.GetConnByUfrag("pendingcap", false, net.IPv4(127, 0, 0, 1))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pktConn.Close() }()

	idle1, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer idle1.Close()
	idle2, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer idle2.Close()
	waitUntilPendingCount(t, mux, 2)

	rejected, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer rejected.Close()
	assertPeerClosed(t, rejected)

	// Completing idle1's handshake frees a pending slot so a new peer is admitted.
	want1 := writeSTUNBindingFrame(t, idle1, "pendingcap:p1")
	_ = pktConn.SetReadDeadline(time.Now().Add(tcpCloseTestTimeout))
	buf := make([]byte, 512)
	n, _, err := pktConn.ReadFrom(buf)
	if err != nil || !bytes.Equal(buf[:n], want1) {
		t.Fatalf("idle1 ReadFrom = (%d, %v)", n, err)
	}
	waitUntilPendingCount(t, mux, 1)

	admitted, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer admitted.Close()
	want3 := writeSTUNBindingFrame(t, admitted, "pendingcap:p3")
	n, _, err = pktConn.ReadFrom(buf)
	if err != nil || !bytes.Equal(buf[:n], want3) {
		t.Fatalf("admitted ReadFrom after freeing pending slot = (%d, %v)", n, err)
	}
}

func TestPassiveTCPMuxBoundsSocketsPerUfrag(t *testing.T) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	mux, err := newPassiveTCPMux(passiveTCPMuxConfig{
		listener:             ln,
		maxPendingHandshakes: 8,
		maxSocketsPerUfrag:   2,
		maxTotalSockets:      8,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = mux.Close() }()

	pktConn, err := mux.GetConnByUfrag("ufragcap", false, net.IPv4(127, 0, 0, 1))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pktConn.Close() }()

	peer1, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer peer1.Close()
	peer2, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer peer2.Close()

	writeSTUNBindingFrame(t, peer1, "ufragcap:p1")
	writeSTUNBindingFrame(t, peer2, "ufragcap:p2")

	_ = pktConn.SetReadDeadline(time.Now().Add(tcpCloseTestTimeout))
	buf := make([]byte, 512)
	for range 2 {
		if _, _, err := pktConn.ReadFrom(buf); err != nil {
			t.Fatalf("ReadFrom initial peers: %v", err)
		}
	}
	waitUntilActiveSockets(t, mux, 2)

	// A 3rd socket for the same ufrag exceeds maxSocketsPerUfrag and must close.
	overflow, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer overflow.Close()
	writeSTUNBindingFrame(t, overflow, "ufragcap:p3")
	assertPeerClosed(t, overflow)
	waitUntilPendingZero(t, mux)
	waitUntilActiveSockets(t, mux, 2)

	// Existing sockets stay healthy, and closing one frees a slot for peer4.
	writeRawFrame(t, peer2, []byte("peer2-alive"))
	n, rAddr, err := pktConn.ReadFrom(buf)
	if err != nil || rAddr.String() != peer2.LocalAddr().String() || !bytes.Equal(buf[:n], []byte("peer2-alive")) {
		t.Fatalf("peer2 read after overflow rejection = (%q, %v, %v)", buf[:n], rAddr, err)
	}

	_ = peer1.Close()
	waitUntilActiveSockets(t, mux, 1)

	peer4, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer peer4.Close()
	want4 := writeSTUNBindingFrame(t, peer4, "ufragcap:p4")
	n, rAddr, err = pktConn.ReadFrom(buf)
	if err != nil || rAddr.String() != peer4.LocalAddr().String() || !bytes.Equal(buf[:n], want4) {
		t.Fatalf("peer4 ReadFrom after freeing slot = (%d, %v, %v)", n, rAddr, err)
	}
}

func TestPassiveTCPMuxBoundsTotalSockets(t *testing.T) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	mux, err := newPassiveTCPMux(passiveTCPMuxConfig{
		listener:             ln,
		maxPendingHandshakes: 8,
		maxSocketsPerUfrag:   8,
		maxTotalSockets:      3,
	})
	if err != nil {
		t.Fatal(err)
	}

	ip := net.IPv4(127, 0, 0, 1)
	u1, err := mux.GetConnByUfrag("u1", false, ip)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = u1.Close() }()
	u2, err := mux.GetConnByUfrag("u2", false, ip)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = u2.Close() }()

	peer1, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer peer1.Close()
	writeSTUNBindingFrame(t, peer1, "u1:a")
	_ = u1.SetReadDeadline(time.Now().Add(tcpCloseTestTimeout))
	buf := make([]byte, 512)
	if _, _, err := u1.ReadFrom(buf); err != nil {
		t.Fatal(err)
	}

	peer2, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer peer2.Close()
	writeSTUNBindingFrame(t, peer2, "u2:b")
	_ = u2.SetReadDeadline(time.Now().Add(tcpCloseTestTimeout))
	if _, _, err := u2.ReadFrom(buf); err != nil {
		t.Fatal(err)
	}
	waitUntilActiveSockets(t, mux, 2)

	idlePending, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer idlePending.Close()
	waitUntilPendingCount(t, mux, 1)

	// 2 active + 1 pending == maxTotalSockets (3); 4th dial must be rejected immediately.
	overflow, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer overflow.Close()
	assertPeerClosed(t, overflow)

	// Releasing one active socket restores headroom below maxTotalSockets.
	_ = peer1.Close()
	waitUntilActiveSockets(t, mux, 1)

	peer3, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer peer3.Close()
	want3 := writeSTUNBindingFrame(t, peer3, "u1:c")
	n, _, err := u1.ReadFrom(buf)
	if err != nil || !bytes.Equal(buf[:n], want3) {
		t.Fatalf("peer3 ReadFrom after freeing total slot = (%d, %v)", n, err)
	}

	if err := mux.Close(); err != nil {
		t.Fatal(err)
	}
	mux.mu.Lock()
	pending, active, conns := len(mux.pending), mux.activeSockets, len(mux.conns)
	mux.mu.Unlock()
	if pending != 0 || active != 0 || conns != 0 {
		t.Fatalf("mux retained state after Close: pending=%d active=%d conns=%d", pending, active, conns)
	}
}

type scriptedAcceptListener struct {
	net.Listener
	mu          sync.Mutex
	queuedErrs  []error
	errorServed chan error
}

func (l *scriptedAcceptListener) pushErrors(errs ...error) {
	l.mu.Lock()
	l.queuedErrs = append(l.queuedErrs, errs...)
	l.mu.Unlock()
}

func (l *scriptedAcceptListener) Accept() (net.Conn, error) {
	l.mu.Lock()
	if len(l.queuedErrs) > 0 {
		err := l.queuedErrs[0]
		l.queuedErrs = l.queuedErrs[1:]
		l.mu.Unlock()
		if l.errorServed != nil {
			select {
			case l.errorServed <- err:
			default:
			}
		}
		return nil, err
	}
	l.mu.Unlock()
	return l.Listener.Accept()
}

func TestPassiveTCPMuxAcceptLoopTransientErrorBackoffAndRecovery(t *testing.T) {
	rawLn, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ln := &scriptedAcceptListener{
		Listener: rawLn,
		queuedErrs: []error{
			syscall.EMFILE,
			syscall.EMFILE,
			syscall.EMFILE,
		},
	}

	var backoffMu sync.Mutex
	var observedBackoffs []time.Duration
	backoffRecorded := make(chan time.Duration, 8)
	mux, err := newPassiveTCPMux(passiveTCPMuxConfig{
		listener:             ln,
		acceptBackoffInitial: 5 * time.Millisecond,
		acceptBackoffMax:     15 * time.Millisecond,
		waitBackoff: func(d time.Duration, closed <-chan struct{}) bool {
			backoffMu.Lock()
			observedBackoffs = append(observedBackoffs, d)
			backoffMu.Unlock()
			backoffRecorded <- d
			select {
			case <-closed:
				return false
			default:
				return true
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = mux.Close() }()

	// Verify exponential doubling capped at acceptBackoffMax: 5ms, 10ms, 15ms.
	wantFirstBurst := []time.Duration{5 * time.Millisecond, 10 * time.Millisecond, 15 * time.Millisecond}
	for index, want := range wantFirstBurst {
		select {
		case got := <-backoffRecorded:
			if got != want {
				t.Fatalf("backoff[%d] = %v, want %v", index, got, want)
			}
		case <-time.After(tcpCloseTestTimeout):
			t.Fatalf("timed out waiting for backoff[%d]", index)
		}
	}

	// After transient errors clear, acceptLoop must stay alive and serve peers.
	pktConn, err := mux.GetConnByUfrag("recover", false, net.IPv4(127, 0, 0, 1))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pktConn.Close() }()

	peer1, err := net.Dial("tcp", rawLn.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer peer1.Close()
	want1 := writeSTUNBindingFrame(t, peer1, "recover:p1")
	_ = pktConn.SetReadDeadline(time.Now().Add(tcpCloseTestTimeout))
	buf := make([]byte, 512)
	n, _, err := pktConn.ReadFrom(buf)
	if err != nil || !bytes.Equal(buf[:n], want1) {
		t.Fatalf("peer1 ReadFrom after EMFILE recovery = (%d, %v)", n, err)
	}

	// Queue one more transient error before peer2 arrives: backoff must have
	// reset back to acceptBackoffInitial (5ms) after peer1 succeeded.
	ln.pushErrors(syscall.EMFILE)
	peer2, err := net.Dial("tcp", rawLn.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer peer2.Close()
	want2 := writeSTUNBindingFrame(t, peer2, "recover:p2")
	n, _, err = pktConn.ReadFrom(buf)
	if err != nil || !bytes.Equal(buf[:n], want2) {
		t.Fatalf("peer2 ReadFrom after backoff reset = (%d, %v)", n, err)
	}

	select {
	case got := <-backoffRecorded:
		if got != 5*time.Millisecond {
			t.Fatalf("backoff after recovery = %v, want reset 5ms", got)
		}
	case <-time.After(tcpCloseTestTimeout):
		t.Fatal("expected post-recovery backoff sample")
	}

	backoffMu.Lock()
	total := len(observedBackoffs)
	backoffMu.Unlock()
	if total != 4 {
		t.Fatalf("observed backoff count = %d, want 4", total)
	}
}

type repeatingErrorListener struct {
	addr    *net.TCPAddr
	err     error
	entered chan struct{}
	once    sync.Once
	closed  chan struct{}
	closeOp sync.Once
}

func (l *repeatingErrorListener) Accept() (net.Conn, error) {
	select {
	case <-l.closed:
		return nil, net.ErrClosed
	default:
	}
	l.once.Do(func() { close(l.entered) })
	return nil, l.err
}

func (l *repeatingErrorListener) Close() error {
	l.closeOp.Do(func() { close(l.closed) })
	return nil
}

func (l *repeatingErrorListener) Addr() net.Addr { return l.addr }

func TestPassiveTCPMuxCloseInterruptsAcceptBackoff(t *testing.T) {
	ln := &repeatingErrorListener{
		addr:    &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 41235},
		err:     syscall.EMFILE,
		entered: make(chan struct{}),
		closed:  make(chan struct{}),
	}
	mux, err := newPassiveTCPMux(passiveTCPMuxConfig{
		listener:             ln,
		localAddr:            ln.addr,
		acceptBackoffInitial: 10 * time.Second,
		acceptBackoffMax:     10 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}

	select {
	case <-ln.entered:
	case <-time.After(tcpCloseTestTimeout):
		_ = mux.Close()
		t.Fatal("acceptLoop did not hit transient accept error")
	}

	started := time.Now()
	closed := make(chan error, 1)
	go func() { closed <- mux.Close() }()
	select {
	case err := <-closed:
		if err != nil {
			t.Fatalf("mux.Close error: %v", err)
		}
	case <-time.After(tcpCloseFastBound):
		t.Fatalf("mux.Close blocked on accept backoff > %v", tcpCloseFastBound)
	}
	if elapsed := time.Since(started); elapsed > tcpCloseFastBound {
		t.Fatalf("mux.Close took %v during accept backoff, want <= %v", elapsed, tcpCloseFastBound)
	}
}

func TestPassiveTCPMuxAcceptLoopStopsOnPermanentError(t *testing.T) {
	cases := []struct {
		name string
		err  error
	}{
		{name: "net_err_closed", err: net.ErrClosed},
		{name: "io_eof", err: io.EOF},
		{name: "ebadf", err: syscall.EBADF},
		{name: "einval", err: syscall.EINVAL},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var backoffCalls atomic.Int32
			ln := &repeatingErrorListener{
				addr:    &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 41236},
				err:     tc.err,
				entered: make(chan struct{}),
				closed:  make(chan struct{}),
			}
			mux, err := newPassiveTCPMux(passiveTCPMuxConfig{
				listener:  ln,
				localAddr: ln.addr,
				waitBackoff: func(_ time.Duration, _ <-chan struct{}) bool {
					backoffCalls.Add(1)
					return false
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			select {
			case <-ln.entered:
			case <-time.After(tcpCloseTestTimeout):
				_ = mux.Close()
				t.Fatal("acceptLoop never called Accept")
			}
			if err := mux.Close(); err != nil {
				t.Fatalf("mux.Close: %v", err)
			}
			if got := backoffCalls.Load(); got != 0 {
				t.Fatalf("permanent accept error %v triggered %d backoff calls, want 0", tc.err, got)
			}
		})
	}
}

func TestPassiveTCPMuxAttachConnLimitError(t *testing.T) {
	pc := newTCPPacketConn(tcpPacketConnConfig{
		localAddr: &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 50001},
		maxConns:  1,
	})
	defer func() { _ = pc.Close() }()

	c1, p1 := net.Pipe()
	defer p1.Close()
	c2, p2 := net.Pipe()
	defer p2.Close()

	entry, err := pc.attachConn(c1, &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 60001})
	if err != nil {
		t.Fatalf("first attachConn: %v", err)
	}
	if _, err := pc.attachConn(c2, &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 60002}); !errors.Is(err, errTCPConnLimitReached) {
		t.Fatalf("second attachConn = %v, want errTCPConnLimitReached", err)
	}
	_ = c2.Close()
	go pc.serveConn(entry, nil)
}

func waitUntilPendingCount(t *testing.T, mux *passiveTCPMux, want int) {
	t.Helper()
	deadline := time.Now().Add(tcpCloseTestTimeout)
	for time.Now().Before(deadline) {
		mux.mu.Lock()
		got := len(mux.pending)
		mux.mu.Unlock()
		if got == want {
			return
		}
		time.Sleep(time.Millisecond)
	}
	mux.mu.Lock()
	got := len(mux.pending)
	mux.mu.Unlock()
	t.Fatalf("mux.pending count = %d, want %d", got, want)
}

func waitUntilActiveSockets(t *testing.T, mux *passiveTCPMux, want int) {
	t.Helper()
	deadline := time.Now().Add(tcpCloseTestTimeout)
	for time.Now().Before(deadline) {
		mux.mu.Lock()
		got := mux.activeSockets
		mux.mu.Unlock()
		if got == want {
			return
		}
		time.Sleep(time.Millisecond)
	}
	mux.mu.Lock()
	got := mux.activeSockets
	mux.mu.Unlock()
	t.Fatalf("mux.activeSockets = %d, want %d", got, want)
}

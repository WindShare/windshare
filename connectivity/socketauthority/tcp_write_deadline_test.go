package socketauthority

import (
	"bytes"
	"errors"
	"io"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

type scriptWriteResult struct {
	n   int
	err error
}

// scriptedTCPConn is an in-memory net.Conn double for deterministically driving
// partial writes, blocked writes interrupted by SetWriteDeadline, and write
// deadline ordering without kernel buffer timing dependence.
type scriptedTCPConn struct {
	localAddr  net.Addr
	remoteAddr net.Addr

	mu              sync.Mutex
	closed          bool
	closedCh        chan struct{}
	writeDeadline   time.Time
	deadlineHistory []time.Time
	deadlineCh      chan struct{}
	written         bytes.Buffer
	writeCount      atomic.Int32

	// onWrite, when non-nil, overrides default write buffering.
	onWrite func(c *scriptedTCPConn, p []byte) (int, error)
}

func newScriptedTCPConn(localAddr, remoteAddr net.Addr) *scriptedTCPConn {
	return &scriptedTCPConn{
		localAddr:  localAddr,
		remoteAddr: remoteAddr,
		closedCh:   make(chan struct{}),
		deadlineCh: make(chan struct{}),
	}
}

func (c *scriptedTCPConn) Read(_ []byte) (int, error) {
	<-c.closedCh
	return 0, net.ErrClosed
}

func (c *scriptedTCPConn) Write(p []byte) (int, error) {
	c.writeCount.Add(1)
	if c.onWrite != nil {
		return c.onWrite(c, p)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return 0, net.ErrClosed
	}
	if !c.writeDeadline.IsZero() && !c.writeDeadline.After(time.Now()) {
		return 0, os.ErrDeadlineExceeded
	}
	return c.written.Write(p)
}

func (c *scriptedTCPConn) Close() error {
	c.mu.Lock()
	if !c.closed {
		c.closed = true
		close(c.closedCh)
	}
	c.mu.Unlock()
	return nil
}

func (c *scriptedTCPConn) LocalAddr() net.Addr  { return c.localAddr }
func (c *scriptedTCPConn) RemoteAddr() net.Addr { return c.remoteAddr }

func (c *scriptedTCPConn) SetDeadline(t time.Time) error {
	return c.SetWriteDeadline(t)
}

func (c *scriptedTCPConn) SetReadDeadline(_ time.Time) error { return nil }

func (c *scriptedTCPConn) SetWriteDeadline(t time.Time) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return net.ErrClosed
	}
	c.writeDeadline = t
	c.deadlineHistory = append(c.deadlineHistory, t)
	close(c.deadlineCh)
	c.deadlineCh = make(chan struct{})
	return nil
}

func (c *scriptedTCPConn) isClosed() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closed
}

func (c *scriptedTCPConn) lastWriteDeadline() (time.Time, int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.writeDeadline, len(c.deadlineHistory)
}

func (c *scriptedTCPConn) deadlineSignal() (time.Time, <-chan struct{}) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.writeDeadline, c.deadlineCh
}

func TestTCPPacketConnPartialWriteDetachesAndClosesOnlyCorruptedStream(t *testing.T) {
	const partialBytes = 3
	cases := []struct {
		name    string
		result  scriptWriteResult
		wantErr error
	}{
		{
			name:    "deadline_interrupted_partial_write",
			result:  scriptWriteResult{n: partialBytes, err: os.ErrDeadlineExceeded},
			wantErr: os.ErrDeadlineExceeded,
		},
		{
			name:    "nil_error_short_write",
			result:  scriptWriteResult{n: partialBytes, err: nil},
			wantErr: io.ErrShortWrite,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			localAddr := &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 50001}
			pc := newTCPPacketConn(tcpPacketConnConfig{localAddr: localAddr})
			defer func() { _ = pc.Close() }()

			peer1Addr := &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 60001}
			peer1 := newScriptedTCPConn(localAddr, peer1Addr)
			peer1.onWrite = func(_ *scriptedTCPConn, _ []byte) (int, error) {
				return tc.result.n, tc.result.err
			}
			entry1, err := pc.attachConn(peer1, peer1Addr)
			if err != nil {
				t.Fatalf("attach peer1: %v", err)
			}
			go pc.serveConn(entry1, nil)

			// Attach a healthy sibling peer on the same tcpPacketConn.
			peer2Addr := &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 60002}
			peer2Server, peer2Client := net.Pipe()
			defer peer2Client.Close()
			entry2, err := pc.attachConn(peer2Server, peer2Addr)
			if err != nil {
				t.Fatalf("attach peer2: %v", err)
			}
			go pc.serveConn(entry2, nil)

			n, err := pc.writeTo([]byte("corrupted-frame-payload"), peer1Addr)
			if n != 0 || !errors.Is(err, tc.wantErr) {
				t.Fatalf("writeTo(peer1) = (%d, %v), want (0, %v)", n, err, tc.wantErr)
			}
			if !peer1.isClosed() {
				t.Fatal("partial write left desynchronized peer1 TCP stream open")
			}

			// Peer 1 must be detached immediately so follow-up writes fail closed
			// without touching peer1.Write again.
			n, err = pc.writeTo([]byte("after-partial"), peer1Addr)
			if n != 0 || !errors.Is(err, io.ErrClosedPipe) {
				t.Fatalf("second writeTo(peer1) = (%d, %v), want (0, io.ErrClosedPipe)", n, err)
			}
			if got := peer1.writeCount.Load(); got != 1 {
				t.Fatalf("peer1 write count = %d, want 1", got)
			}

			// Healthy sibling peer 2 must remain unaffected and properly framed.
			wantSibling := []byte("sibling-still-aligned")
			readDone := make(chan error, 1)
			go func() {
				buf := make([]byte, 64)
				rn, rErr := readStreamingPacket(peer2Client, buf)
				if rErr != nil {
					readDone <- rErr
					return
				}
				if !bytes.Equal(buf[:rn], wantSibling) {
					readDone <- io.ErrUnexpectedEOF
					return
				}
				readDone <- nil
			}()
			if wn, wErr := pc.writeTo(wantSibling, peer2Addr); wErr != nil || wn != len(wantSibling) {
				t.Fatalf("writeTo(peer2) = (%d, %v), want (%d, nil)", wn, wErr, len(wantSibling))
			}
			if rErr := <-readDone; rErr != nil {
				t.Fatalf("peer2 read after peer1 partial write: %v", rErr)
			}
		})
	}
}

func TestTCPPacketConnZeroByteWriteTimeoutKeepsStreamOpen(t *testing.T) {
	localAddr := &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 50002}
	pc := newTCPPacketConn(tcpPacketConnConfig{localAddr: localAddr})
	defer func() { _ = pc.Close() }()

	peerAddr := &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 60003}
	peer := newScriptedTCPConn(localAddr, peerAddr)
	entry, err := pc.attachConn(peer, peerAddr)
	if err != nil {
		t.Fatalf("attach peer: %v", err)
	}
	go pc.serveConn(entry, nil)

	if err := pc.setWriteDeadline(time.Now().Add(-time.Second)); err != nil {
		t.Fatalf("setWriteDeadline(past): %v", err)
	}
	if n, err := pc.writeTo([]byte("zero-byte-timeout"), peerAddr); n != 0 || !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("writeTo(expired) = (%d, %v), want (0, os.ErrDeadlineExceeded)", n, err)
	}
	if peer.isClosed() {
		t.Fatal("zero-byte write timeout closed an aligned TCP stream")
	}

	if err := pc.setWriteDeadline(time.Time{}); err != nil {
		t.Fatalf("setWriteDeadline(zero): %v", err)
	}
	payload := []byte("recovered-after-clear")
	if n, err := pc.writeTo(payload, peerAddr); err != nil || n != len(payload) {
		t.Fatalf("writeTo(cleared) = (%d, %v), want (%d, nil)", n, err, len(payload))
	}

	peer.mu.Lock()
	raw := append([]byte(nil), peer.written.Bytes()...)
	peer.mu.Unlock()
	var want bytes.Buffer
	appendRFC4571(&want, payload)
	if !bytes.Equal(raw, want.Bytes()) {
		t.Fatalf("wire bytes = %x, want %x", raw, want.Bytes())
	}
}

func TestTCPPacketConnPartialWriteBlocksQueuedConcurrentWriter(t *testing.T) {
	localAddr := &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 50003}
	pc := newTCPPacketConn(tcpPacketConnConfig{localAddr: localAddr})
	defer func() { _ = pc.Close() }()

	writeEntered := make(chan struct{})
	releaseWrite := make(chan struct{})
	peerAddr := &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 60004}
	peer := newScriptedTCPConn(localAddr, peerAddr)
	peer.onWrite = func(_ *scriptedTCPConn, _ []byte) (int, error) {
		close(writeEntered)
		<-releaseWrite
		return 2, os.ErrDeadlineExceeded
	}
	entry, err := pc.attachConn(peer, peerAddr)
	if err != nil {
		t.Fatalf("attach peer: %v", err)
	}
	go pc.serveConn(entry, nil)

	firstErr := make(chan error, 1)
	go func() {
		_, wErr := pc.writeTo([]byte("first-frame"), peerAddr)
		firstErr <- wErr
	}()
	<-writeEntered

	// Force the second writer to resolve entry under pc.mu before the first
	// write fails so it waits directly on entry.writeMu rather than missing the map.
	lookupSeen := make(chan struct{})
	signalAddr := &lookupSignalAddr{Addr: peerAddr, seen: lookupSeen}
	secondErr := make(chan error, 1)
	go func() {
		_, wErr := pc.writeTo([]byte("second-frame"), signalAddr)
		secondErr <- wErr
	}()
	<-lookupSeen
	// Acquiring pc.mu proves the second writer has already left the map lookup
	// with entry in hand and is proceeding to entry.writeMu while entry is still attached.
	pc.mu.Lock()
	stillAttached := pc.conns[peerAddr.String()] == entry
	pc.mu.Unlock()
	if !stillAttached {
		t.Fatal("entry detached before partial write returned")
	}

	close(releaseWrite)

	if err := <-firstErr; !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("first writeTo err = %v, want os.ErrDeadlineExceeded", err)
	}
	if err := <-secondErr; !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("queued second writeTo err = %v, want io.ErrClosedPipe", err)
	}
	if got := peer.writeCount.Load(); got != 1 {
		t.Fatalf("conn.Write called %d times, want 1 (queued writer must not write onto desynced stream)", got)
	}
	if !peer.isClosed() {
		t.Fatal("peer connection not closed after partial write")
	}
}

type lookupSignalAddr struct {
	net.Addr
	seen chan struct{}
	once sync.Once
}

func (a *lookupSignalAddr) String() string {
	a.once.Do(func() { close(a.seen) })
	return a.Addr.String()
}

func TestTCPPacketConnSetWriteDeadlineInterruptsBlockedWriteWithoutDeadlock(t *testing.T) {
	cases := []struct {
		name           string
		partialWritten int
		useSetDeadline bool
		wantClosed     bool
	}{
		{
			name:           "set_write_deadline_zero_bytes_keeps_stream_open",
			partialWritten: 0,
			useSetDeadline: false,
			wantClosed:     false,
		},
		{
			name:           "set_deadline_partial_bytes_closes_corrupted_stream",
			partialWritten: 2,
			useSetDeadline: true,
			wantClosed:     true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				localAddr := &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 50004}
				pc := newTCPPacketConn(tcpPacketConnConfig{localAddr: localAddr})
				handle := newSharedTCPPacketConn(pc)
				defer func() { _ = handle.Close() }()

				writeBlocked := make(chan struct{})
				peerAddr := &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 60005}
				peer := newScriptedTCPConn(localAddr, peerAddr)
				peer.onWrite = func(c *scriptedTCPConn, _ []byte) (int, error) {
					close(writeBlocked)
					for {
						dl, ch := c.deadlineSignal()
						if !dl.IsZero() {
							return tc.partialWritten, os.ErrDeadlineExceeded
						}
						select {
						case <-ch:
						case <-c.closedCh:
							return 0, net.ErrClosed
						}
					}
				}
				entry, err := pc.attachConn(peer, peerAddr)
				if err != nil {
					t.Fatalf("attach peer: %v", err)
				}
				go pc.serveConn(entry, nil)

				writeErr := make(chan error, 1)
				go func() {
					_, wErr := handle.WriteTo([]byte("blocked-payload"), peerAddr)
					writeErr <- wErr
				}()
				<-writeBlocked
				synctest.Wait()

				// SetWriteDeadline / SetDeadline must NOT acquire entry.writeMu;
				// otherwise this call would deadlock behind the blocked Write it
				// is meant to interrupt (breaking pion/ice abortIO and netctx).
				if tc.useSetDeadline {
					if err := handle.SetDeadline(time.Now()); err != nil {
						t.Fatalf("SetDeadline during blocked write: %v", err)
					}
				} else {
					if err := handle.SetWriteDeadline(time.Now()); err != nil {
						t.Fatalf("SetWriteDeadline during blocked write: %v", err)
					}
				}
				if err := <-writeErr; !errors.Is(err, os.ErrDeadlineExceeded) {
					t.Fatalf("blocked WriteTo err = %v, want os.ErrDeadlineExceeded", err)
				}
				if peer.isClosed() != tc.wantClosed {
					t.Fatalf("peer.isClosed() = %v, want %v", peer.isClosed(), tc.wantClosed)
				}
			})
		})
	}
}

func TestTCPPacketConnWriteDeadlineSequenceRejectsStaleOverwrite(t *testing.T) {
	localAddr := &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 50005}
	peerAddr := &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 60006}

	t.Run("stale_sequence_cannot_overwrite_newer_deadline", func(t *testing.T) {
		conn := newScriptedTCPConn(localAddr, peerAddr)
		entry := &framedTCPConn{conn: conn, remoteAddr: peerAddr, remoteKey: peerAddr.String()}

		stale := time.Now().Add(-time.Minute)
		cleared := time.Time{}

		// Simulate a newer setWriteDeadline(seq=2) winning the race against an
		// older attachConn or setWriteDeadline(seq=1).
		if err := entry.applyWriteDeadline(cleared, 2); err != nil {
			t.Fatalf("applyWriteDeadline(seq=2): %v", err)
		}
		if err := entry.applyWriteDeadline(stale, 1); err != nil {
			t.Fatalf("applyWriteDeadline(seq=1): %v", err)
		}

		dl, calls := conn.lastWriteDeadline()
		if !dl.IsZero() {
			t.Fatalf("final deadline = %v, want zero (stale seq=1 overwrote seq=2)", dl)
		}
		if calls != 1 {
			t.Fatalf("SetWriteDeadline call count = %d, want 1", calls)
		}
	})

	t.Run("attach_after_cleared_deadline_skips_redundant_call_and_tracks_seq", func(t *testing.T) {
		pc := newTCPPacketConn(tcpPacketConnConfig{localAddr: localAddr})
		defer func() { _ = pc.Close() }()

		if err := pc.setWriteDeadline(time.Now().Add(-time.Second)); err != nil {
			t.Fatal(err)
		}
		if err := pc.setWriteDeadline(time.Time{}); err != nil {
			t.Fatal(err)
		}

		conn := newScriptedTCPConn(localAddr, peerAddr)
		entry, err := pc.attachConn(conn, peerAddr)
		if err != nil {
			t.Fatal(err)
		}
		go pc.serveConn(entry, nil)

		if _, calls := conn.lastWriteDeadline(); calls != 0 {
			t.Fatalf("attachConn called SetWriteDeadline %d times for zero deadline, want 0", calls)
		}
		// Any stale sequence <= 2 must be ignored, while sequence 3 applies.
		if err := entry.applyWriteDeadline(time.Now().Add(-time.Hour), 2); err != nil {
			t.Fatal(err)
		}
		if _, calls := conn.lastWriteDeadline(); calls != 0 {
			t.Fatalf("stale seq=2 applied after zero-deadline attach (calls=%d)", calls)
		}
		next := time.Now().Add(time.Minute)
		if err := pc.setWriteDeadline(next); err != nil {
			t.Fatal(err)
		}
		if got, calls := conn.lastWriteDeadline(); calls != 1 || !got.Equal(next) {
			t.Fatalf("deadline after seq=3 = (%v, calls=%d), want (%v, 1)", got, calls, next)
		}
	})

	t.Run("concurrent_attach_and_clear_never_leaves_stale_expired_deadline", func(t *testing.T) {
		const iterations = 64
		for i := range iterations {
			pc := newTCPPacketConn(tcpPacketConnConfig{localAddr: localAddr})
			expired := time.Now().Add(-time.Minute)
			if err := pc.setWriteDeadline(expired); err != nil {
				_ = pc.Close()
				t.Fatalf("iter %d setWriteDeadline(expired): %v", i, err)
			}

			rAddr := &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 61000 + i}
			conn := newScriptedTCPConn(localAddr, rAddr)

			start := make(chan struct{})
			var wg sync.WaitGroup
			var attached *framedTCPConn
			var attachErr error
			wg.Go(func() {
				<-start
				attached, attachErr = pc.attachConn(conn, rAddr)
			})
			wg.Go(func() {
				<-start
				_ = pc.setWriteDeadline(time.Time{})
			})
			close(start)
			wg.Wait()

			if attachErr != nil {
				_ = pc.Close()
				t.Fatalf("iter %d attachConn: %v", i, attachErr)
			}
			go pc.serveConn(attached, nil)

			if dl, _ := conn.lastWriteDeadline(); !dl.IsZero() {
				_ = pc.Close()
				t.Fatalf("iter %d final write deadline = %v, want zero", i, dl)
			}
			if _, err := pc.writeTo([]byte("ok"), rAddr); err != nil {
				_ = pc.Close()
				t.Fatalf("iter %d writeTo after cleared deadline failed: %v", i, err)
			}
			_ = pc.Close()
		}
	})
}

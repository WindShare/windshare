package socketauthority

import (
	"fmt"
	"io"
	"net"
	"os"
	"sync"
	"time"
)

type framedPacket struct {
	data       []byte
	remoteAddr net.Addr
}

type framedTCPConn struct {
	conn       net.Conn
	remoteAddr net.Addr
	remoteKey  string
	writeMu    sync.Mutex
	closeOnce  sync.Once
	closeErr   error
}

func (f *framedTCPConn) close() error {
	f.closeOnce.Do(func() {
		f.closeErr = f.conn.Close()
	})
	return f.closeErr
}

type tcpPacketConnConfig struct {
	localAddr     *net.TCPAddr
	queueCapacity int
	claimed       bool
	initialRefs   int
	now           func() time.Time
	onClose       func(*tcpPacketConn)
}

// tcpPacketConn presents all accepted passive TCP streams belonging to one
// local (ufrag, IP) pair as a single packet-oriented source/sink.
type tcpPacketConn struct {
	localAddr *net.TCPAddr
	recvCh    chan framedPacket
	now       func() time.Time
	onClose   func(*tcpPacketConn)

	closedCh chan struct{}
	doneCh   chan struct{}

	mu                 sync.Mutex
	closed             bool
	claimed            bool
	refs               int
	writeDeadline      time.Time
	unclaimedTimerStop timerStopper
	conns              map[string]*framedTCPConn

	wg sync.WaitGroup
}

func newTCPPacketConn(cfg tcpPacketConnConfig) *tcpPacketConn {
	now := cfg.now
	if now == nil {
		now = time.Now
	}
	queueCap := cfg.queueCapacity
	if queueCap <= 0 {
		queueCap = tcpMuxReadQueueCapacity
	}
	return &tcpPacketConn{
		localAddr: cloneTCPAddr(cfg.localAddr),
		recvCh:    make(chan framedPacket, queueCap),
		now:       now,
		onClose:   cfg.onClose,
		closedCh:  make(chan struct{}),
		doneCh:    make(chan struct{}),
		claimed:   cfg.claimed,
		refs:      cfg.initialRefs,
		conns:     make(map[string]*framedTCPConn),
	}
}

func (c *tcpPacketConn) startUnclaimedTimer(ttl time.Duration, afterFunc func(time.Duration, func()) timerStopper) {
	if ttl <= 0 || afterFunc == nil {
		return
	}
	c.mu.Lock()
	if c.closed || c.claimed {
		c.mu.Unlock()
		return
	}
	c.unclaimedTimerStop = afterFunc(ttl, c.closeIfUnclaimed)
	c.mu.Unlock()
}

// claim marks a packet connection owned by a GetConnByUfrag caller, cancels any
// unclaimed STUN TTL timer, and increments its handle reference count.
func (c *tcpPacketConn) claim() bool {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return false
	}
	c.claimed = true
	stopTimer := c.unclaimedTimerStop
	c.unclaimedTimerStop = nil
	c.refs++
	c.mu.Unlock()
	if stopTimer != nil {
		stopTimer()
	}
	return true
}

func (c *tcpPacketConn) closeIfUnclaimed() {
	c.mu.Lock()
	if c.closed || c.claimed {
		c.mu.Unlock()
		return
	}
	conns, stopTimer, started := c.beginCloseLocked()
	c.mu.Unlock()
	if started {
		c.finishClose(conns, stopTimer)
	}
}

func (c *tcpPacketConn) attachConn(conn net.Conn, remoteAddr net.Addr) (*framedTCPConn, error) {
	remoteKey := remoteAddr.String()

	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil, io.ErrClosedPipe
	}
	if _, exists := c.conns[remoteKey]; exists {
		c.mu.Unlock()
		return nil, fmt.Errorf("%w: %s", errDuplicateTCPConn, remoteKey)
	}
	entry := &framedTCPConn{
		conn:       conn,
		remoteAddr: remoteAddr,
		remoteKey:  remoteKey,
	}
	c.conns[remoteKey] = entry
	writeDeadline := c.writeDeadline
	c.wg.Add(1)
	c.mu.Unlock()

	if !writeDeadline.IsZero() {
		_ = conn.SetWriteDeadline(writeDeadline)
	}
	return entry, nil
}

func (c *tcpPacketConn) serveConn(entry *framedTCPConn, firstPacket []byte) {
	defer c.wg.Done()
	defer c.detachAndCloseConn(entry)

	if len(firstPacket) > 0 {
		if !c.enqueuePacket(framedPacket{data: firstPacket, remoteAddr: entry.remoteAddr}) {
			return
		}
	}

	buf := make([]byte, tcpMuxReceiveMTU)
	for {
		n, err := readStreamingPacket(entry.conn, buf)
		if err != nil {
			return
		}
		if n == 0 {
			continue
		}
		packet := append([]byte(nil), buf[:n]...)
		if !c.enqueuePacket(framedPacket{data: packet, remoteAddr: entry.remoteAddr}) {
			return
		}
	}
}

func (c *tcpPacketConn) enqueuePacket(pkt framedPacket) bool {
	select {
	case <-c.closedCh:
		return false
	default:
	}
	select {
	case c.recvCh <- pkt:
		return true
	case <-c.closedCh:
		return false
	}
}

func (c *tcpPacketConn) detachAndCloseConn(entry *framedTCPConn) {
	c.mu.Lock()
	if c.conns[entry.remoteKey] == entry {
		delete(c.conns, entry.remoteKey)
	}
	c.mu.Unlock()
	_ = entry.close()
}

func (c *tcpPacketConn) readPacket(
	handleClosed <-chan struct{},
	deadlineChanged <-chan struct{},
	timerCh <-chan time.Time,
) (pkt framedPacket, retry bool, err error) {
	select {
	case <-handleClosed:
		return framedPacket{}, false, io.ErrClosedPipe
	case <-c.closedCh:
		return framedPacket{}, false, io.ErrClosedPipe
	default:
	}
	select {
	case <-handleClosed:
		return framedPacket{}, false, io.ErrClosedPipe
	case <-c.closedCh:
		return framedPacket{}, false, io.ErrClosedPipe
	case <-deadlineChanged:
		return framedPacket{}, true, nil
	case <-timerCh:
		return framedPacket{}, false, os.ErrDeadlineExceeded
	case pkt = <-c.recvCh:
		return pkt, false, nil
	}
}

func (c *tcpPacketConn) writeTo(payload []byte, remoteAddr net.Addr) (int, error) {
	if remoteAddr == nil {
		return 0, io.ErrClosedPipe
	}
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return 0, io.ErrClosedPipe
	}
	entry := c.conns[remoteAddr.String()]
	c.mu.Unlock()
	if entry == nil {
		return 0, io.ErrClosedPipe
	}
	entry.writeMu.Lock()
	defer entry.writeMu.Unlock()
	return writeStreamingPacket(entry.conn, payload)
}

func (c *tcpPacketConn) setWriteDeadline(t time.Time) error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return io.ErrClosedPipe
	}
	c.writeDeadline = t
	conns := make([]*framedTCPConn, 0, len(c.conns))
	for _, entry := range c.conns {
		conns = append(conns, entry)
	}
	c.mu.Unlock()

	var firstErr error
	for _, entry := range conns {
		if err := entry.conn.SetWriteDeadline(t); firstErr == nil && err != nil {
			firstErr = err
		}
	}
	return firstErr
}

func (c *tcpPacketConn) releaseHandle() error {
	c.mu.Lock()
	c.refs--
	if c.refs > 0 {
		c.mu.Unlock()
		return nil
	}
	conns, stopTimer, started := c.beginCloseLocked()
	c.mu.Unlock()
	if started {
		c.finishClose(conns, stopTimer)
	}
	<-c.doneCh
	return nil
}

func (c *tcpPacketConn) Close() error {
	c.mu.Lock()
	conns, stopTimer, started := c.beginCloseLocked()
	c.mu.Unlock()
	if started {
		c.finishClose(conns, stopTimer)
	}
	<-c.doneCh
	return nil
}

func (c *tcpPacketConn) beginCloseLocked() ([]*framedTCPConn, timerStopper, bool) {
	if c.closed {
		return nil, nil, false
	}
	c.closed = true
	close(c.closedCh)
	stopTimer := c.unclaimedTimerStop
	c.unclaimedTimerStop = nil
	conns := make([]*framedTCPConn, 0, len(c.conns))
	for _, entry := range c.conns {
		conns = append(conns, entry)
	}
	clear(c.conns)
	return conns, stopTimer, true
}

func (c *tcpPacketConn) finishClose(conns []*framedTCPConn, stopTimer timerStopper) {
	if stopTimer != nil {
		stopTimer()
	}
	for _, entry := range conns {
		_ = entry.close()
	}
	c.wg.Wait()
	if c.onClose != nil {
		c.onClose(c)
	}
	close(c.doneCh)
}

func (c *tcpPacketConn) LocalAddr() net.Addr {
	return cloneTCPAddr(c.localAddr)
}

// sharedTCPPacketConn is an independently closable, refcounted net.PacketConn
// handle over a tcpPacketConn. Closing one handle unblocks its own reads
// without closing sibling handles until the last reference is released.
type sharedTCPPacketConn struct {
	parent *tcpPacketConn

	mu              sync.Mutex
	closed          bool
	readDeadline    time.Time
	deadlineChanged chan struct{}
	closedCh        chan struct{}
}

func newSharedTCPPacketConn(parent *tcpPacketConn) *sharedTCPPacketConn {
	return &sharedTCPPacketConn{
		parent:          parent,
		deadlineChanged: make(chan struct{}),
		closedCh:        make(chan struct{}),
	}
}

func (s *sharedTCPPacketConn) ReadFrom(b []byte) (int, net.Addr, error) {
	for {
		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			return 0, nil, io.ErrClosedPipe
		}
		deadline := s.readDeadline
		deadlineChanged := s.deadlineChanged
		s.mu.Unlock()

		var timer *time.Timer
		var timerCh <-chan time.Time
		if !deadline.IsZero() {
			remaining := deadline.Sub(s.parent.now())
			if remaining <= 0 {
				return 0, nil, os.ErrDeadlineExceeded
			}
			timer = time.NewTimer(remaining)
			timerCh = timer.C
		}

		pkt, retry, err := s.parent.readPacket(s.closedCh, deadlineChanged, timerCh)
		if timer != nil {
			timer.Stop()
		}
		if retry {
			continue
		}
		if err != nil {
			return 0, nil, err
		}
		if len(b) < len(pkt.data) {
			return 0, pkt.remoteAddr, io.ErrShortBuffer
		}
		return copy(b, pkt.data), pkt.remoteAddr, nil
	}
}

func (s *sharedTCPPacketConn) WriteTo(b []byte, addr net.Addr) (int, error) {
	s.mu.Lock()
	closed := s.closed
	s.mu.Unlock()
	if closed {
		return 0, io.ErrClosedPipe
	}
	return s.parent.writeTo(b, addr)
}

func (s *sharedTCPPacketConn) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	close(s.closedCh)
	s.mu.Unlock()
	return s.parent.releaseHandle()
}

func (s *sharedTCPPacketConn) LocalAddr() net.Addr {
	return s.parent.LocalAddr()
}

func (s *sharedTCPPacketConn) SetReadDeadline(t time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return io.ErrClosedPipe
	}
	s.readDeadline = t
	close(s.deadlineChanged)
	s.deadlineChanged = make(chan struct{})
	return nil
}

func (s *sharedTCPPacketConn) SetWriteDeadline(t time.Time) error {
	s.mu.Lock()
	closed := s.closed
	s.mu.Unlock()
	if closed {
		return io.ErrClosedPipe
	}
	return s.parent.setWriteDeadline(t)
}

func (s *sharedTCPPacketConn) SetDeadline(t time.Time) error {
	if err := s.SetReadDeadline(t); err != nil {
		return err
	}
	return s.SetWriteDeadline(t)
}

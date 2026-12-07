package socketauthority

import (
	"encoding/binary"
	"errors"
	"io"
	"math"
	"net"
	"net/netip"
	"strings"
	"sync"
	"time"

	"github.com/pion/logging"
	"github.com/pion/stun/v4"
)

const (
	// defaultFirstStunBindTimeout bounds how long an accepted TCP socket may
	// stay idle before delivering its initial RFC 4571 STUN Binding Request.
	defaultFirstStunBindTimeout = 30 * time.Second

	// defaultUnclaimedStunConnTTL bounds how long a packet connection created
	// from an early STUN Binding Request lives if no ICE agent claims its ufrag.
	defaultUnclaimedStunConnTTL = 30 * time.Second

	// tcpMuxInitialSTUNMaxBytes caps the initial STUN Binding Request read
	// before a TCP connection is routed to an ICE ufrag.
	tcpMuxInitialSTUNMaxBytes = 512

	// tcpMuxReceiveMTU matches pion/ice's receive MTU for framed packets.
	tcpMuxReceiveMTU = 8192

	// tcpMuxReadQueueCapacity buffers inbound framed packets per ufrag so early
	// STUN checks and small bursts do not immediately block the TCP reader.
	tcpMuxReadQueueCapacity = 64

	// rfc4571HeaderBytes is the 2-byte big-endian length prefix defined by RFC 4571 §2.
	rfc4571HeaderBytes = 2

	// tcpWriteStackBufferBytes avoids a heap allocation when framing typical
	// STUN, DTLS, and SCTP packets onto a TCP stream.
	tcpWriteStackBufferBytes = 2048
)

var (
	errTCPPacketTooLarge     = errors.New("TCP framed packet exceeds RFC 4571 length limit")
	errDuplicateTCPConn      = errors.New("TCP remote address already registered for ufrag")
	errUnexpectedTCPAddrType = errors.New("TCP listener address is not a TCP address")
)

type timerStopper func() bool

type passiveTCPMuxConfig struct {
	listener          net.Listener
	localAddr         *net.TCPAddr
	firstStunTimeout  time.Duration
	unclaimedConnTTL  time.Duration
	readQueueCapacity int
	now               func() time.Time
	// afterFunc must invoke fn asynchronously (matching time.AfterFunc) so
	// timer callbacks never re-enter mux/packetConn locks synchronously.
	afterFunc func(time.Duration, func()) timerStopper
	logger    logging.LeveledLogger
}

type tcpConnKey struct {
	ufrag string
	local netip.Addr
}

// passiveTCPMux multiplexes inbound RFC 6544 passive ICE-TCP connections on one
// bound listener into per-ufrag net.PacketConns.
//
// Lock order: mu -> tcpPacketConn.mu. Neither lock is ever held across blocking
// socket I/O, packetConn teardown, or WaitGroup joins, and handleConn checks
// closed under mu before registering or creating any packet connection so Close
// always drains deterministically without waiting for STUN or alive timers.
type passiveTCPMux struct {
	listener          net.Listener
	localAddr         *net.TCPAddr
	firstStunTimeout  time.Duration
	unclaimedConnTTL  time.Duration
	readQueueCapacity int
	now               func() time.Time
	// afterFunc must invoke fn asynchronously (matching time.AfterFunc) so
	// timer callbacks never re-enter mux/packetConn locks synchronously.
	afterFunc func(time.Duration, func()) timerStopper
	logger    logging.LeveledLogger

	mu        sync.Mutex
	closed    bool
	pending   map[net.Conn]struct{}
	conns     map[tcpConnKey]*tcpPacketConn
	closeDone chan struct{}
	closeErr  error

	wg sync.WaitGroup
}

func newPassiveTCPMux(cfg passiveTCPMuxConfig) (*passiveTCPMux, error) {
	if cfg.listener == nil {
		return nil, ErrInvalid
	}
	localAddr := cfg.localAddr
	if localAddr == nil {
		tcpAddr, ok := cfg.listener.Addr().(*net.TCPAddr)
		if !ok {
			return nil, errUnexpectedTCPAddrType
		}
		localAddr = tcpAddr
	}
	frozenAddr := cloneTCPAddr(localAddr)
	if cfg.firstStunTimeout == 0 {
		cfg.firstStunTimeout = defaultFirstStunBindTimeout
	}
	if cfg.unclaimedConnTTL == 0 {
		cfg.unclaimedConnTTL = defaultUnclaimedStunConnTTL
	}
	if cfg.readQueueCapacity <= 0 {
		cfg.readQueueCapacity = tcpMuxReadQueueCapacity
	}
	if cfg.now == nil {
		cfg.now = time.Now
	}
	if cfg.afterFunc == nil {
		cfg.afterFunc = func(d time.Duration, fn func()) timerStopper {
			timer := time.AfterFunc(d, fn)
			return timer.Stop
		}
	}
	if cfg.logger == nil {
		cfg.logger = logging.NewDefaultLoggerFactory().NewLogger("ice")
	}

	m := &passiveTCPMux{
		listener:          cfg.listener,
		localAddr:         frozenAddr,
		firstStunTimeout:  cfg.firstStunTimeout,
		unclaimedConnTTL:  cfg.unclaimedConnTTL,
		readQueueCapacity: cfg.readQueueCapacity,
		now:               cfg.now,
		afterFunc:         cfg.afterFunc,
		logger:            cfg.logger,
		pending:           make(map[net.Conn]struct{}),
		conns:             make(map[tcpConnKey]*tcpPacketConn),
		closeDone:         make(chan struct{}),
	}
	m.wg.Add(1)
	go m.acceptLoop()
	return m, nil
}

func (m *passiveTCPMux) LocalAddr() net.Addr {
	return cloneTCPAddr(m.localAddr)
}

func (m *passiveTCPMux) acceptLoop() {
	defer m.wg.Done()
	for {
		conn, err := m.listener.Accept()
		if err != nil {
			m.logger.Debugf("passive ICE-TCP accept stopped on %s: %v", m.localAddr, err)
			return
		}
		m.mu.Lock()
		if m.closed {
			m.mu.Unlock()
			_ = conn.Close()
			return
		}
		m.pending[conn] = struct{}{}
		m.wg.Add(1)
		m.mu.Unlock()

		go m.handleConn(conn)
	}
}

func (m *passiveTCPMux) handleConn(conn net.Conn) {
	defer m.wg.Done()

	if m.firstStunTimeout > 0 {
		if err := conn.SetReadDeadline(m.now().Add(m.firstStunTimeout)); err != nil {
			m.logger.Debugf("passive ICE-TCP initial deadline failed on %s: %v", m.localAddr, err)
			m.dropPending(conn)
			return
		}
	}

	initialBuf := make([]byte, tcpMuxInitialSTUNMaxBytes)
	n, err := readStreamingPacket(conn, initialBuf)
	if err != nil {
		m.logger.Debugf("passive ICE-TCP initial packet read failed on %s: %v", m.localAddr, err)
		m.dropPending(conn)
		return
	}
	if err := conn.SetReadDeadline(time.Time{}); err != nil {
		m.logger.Debugf("passive ICE-TCP deadline reset failed on %s: %v", m.localAddr, err)
		m.dropPending(conn)
		return
	}

	firstPacket := append([]byte(nil), initialBuf[:n]...)
	ufrag, ok := extractSTUNBindingUfrag(firstPacket)
	if !ok {
		m.logger.Debugf("passive ICE-TCP rejected non-STUN initial frame on %s", m.localAddr)
		m.dropPending(conn)
		return
	}

	remoteAddr := conn.RemoteAddr()
	if remoteAddr == nil {
		m.dropPending(conn)
		return
	}
	localIP := m.resolveAcceptedLocalIP(conn)
	localKey, ok := normalizeTCPKeyAddr(localIP)
	if !ok {
		m.dropPending(conn)
		return
	}

	// Atomically move conn from pending into an open packet connection while
	// checking closed under mu, eliminating the post-Close zombie window.
	m.mu.Lock()
	delete(m.pending, conn)
	if m.closed {
		m.mu.Unlock()
		_ = conn.Close()
		return
	}
	key := tcpConnKey{ufrag: ufrag, local: localKey}
	pc, attached, attachErr := m.attachAcceptedLocked(key, localIP, conn, remoteAddr)
	m.mu.Unlock()

	if attachErr != nil {
		m.logger.Debugf("passive ICE-TCP attach rejected on %s from %s: %v", m.localAddr, remoteAddr, attachErr)
		_ = conn.Close()
		return
	}
	pc.serveConn(attached, firstPacket)
}

func (m *passiveTCPMux) attachAcceptedLocked(
	key tcpConnKey,
	localIP net.IP,
	conn net.Conn,
	remoteAddr net.Addr,
) (*tcpPacketConn, *framedTCPConn, error) {
	if existing := m.conns[key]; existing != nil {
		attached, err := existing.attachConn(conn, remoteAddr)
		if err == nil {
			return existing, attached, nil
		}
		if !errors.Is(err, io.ErrClosedPipe) {
			return nil, nil, err
		}
		// Existing entry closed concurrently before its onClose detached it.
		delete(m.conns, key)
	}

	pc := m.newPacketConnLocked(key, localIP, true)
	attached, err := pc.attachConn(conn, remoteAddr)
	if err != nil {
		return nil, nil, err
	}
	m.conns[key] = pc
	pc.startUnclaimedTimer(m.unclaimedConnTTL, m.afterFunc)
	return pc, attached, nil
}

func (m *passiveTCPMux) dropPending(conn net.Conn) {
	m.mu.Lock()
	delete(m.pending, conn)
	m.mu.Unlock()
	_ = conn.Close()
}

func (m *passiveTCPMux) GetConnByUfrag(ufrag string, isIPv6 bool, local net.IP) (net.PacketConn, error) {
	if ufrag == "" {
		return nil, ErrInvalid
	}
	localIP := local
	if len(localIP) == 0 {
		localIP = m.localAddr.IP
	}
	localKey, ok := normalizeTCPKeyAddr(localIP)
	if !ok || localKey.Is6() != isIPv6 {
		return nil, ErrInvalid
	}

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil, io.ErrClosedPipe
	}
	key := tcpConnKey{ufrag: ufrag, local: localKey}
	pc := m.conns[key]
	if pc != nil && !pc.claim() {
		// Entry closed concurrently before onClose detached it; replace with a fresh one.
		delete(m.conns, key)
		pc = nil
	}
	if pc == nil {
		pc = m.newPacketConnLocked(key, localIP, false)
		m.conns[key] = pc
	}
	m.mu.Unlock()

	return newSharedTCPPacketConn(pc), nil
}

func (m *passiveTCPMux) RemoveConnByUfrag(ufrag string) {
	if ufrag == "" {
		return
	}
	var removed []*tcpPacketConn
	m.mu.Lock()
	for key, pc := range m.conns {
		if key.ufrag == ufrag {
			delete(m.conns, key)
			removed = append(removed, pc)
		}
	}
	m.mu.Unlock()

	for _, pc := range removed {
		_ = pc.Close()
	}
}

func (m *passiveTCPMux) Close() error {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		<-m.closeDone
		return m.closeErr
	}
	m.closed = true
	pending := make([]net.Conn, 0, len(m.pending))
	for conn := range m.pending {
		pending = append(pending, conn)
	}
	clear(m.pending)
	packetConns := make([]*tcpPacketConn, 0, len(m.conns))
	for _, pc := range m.conns {
		packetConns = append(packetConns, pc)
	}
	clear(m.conns)
	m.mu.Unlock()

	err := m.listener.Close()
	for _, conn := range pending {
		_ = conn.Close()
	}
	for _, pc := range packetConns {
		_ = pc.Close()
	}
	m.wg.Wait()

	m.closeErr = err
	close(m.closeDone)
	return err
}

func (m *passiveTCPMux) newPacketConnLocked(key tcpConnKey, localIP net.IP, fromStun bool) *tcpPacketConn {
	return newTCPPacketConn(tcpPacketConnConfig{
		localAddr:     m.packetLocalAddr(localIP),
		queueCapacity: m.readQueueCapacity,
		claimed:       !fromStun,
		initialRefs:   boolToInt(!fromStun),
		now:           m.now,
		onClose: func(closed *tcpPacketConn) {
			m.mu.Lock()
			if m.conns[key] == closed {
				delete(m.conns, key)
			}
			m.mu.Unlock()
		},
	})
}

func (m *passiveTCPMux) resolveAcceptedLocalIP(conn net.Conn) net.IP {
	// Bound listeners own a fixed local IP (preserving test/rewritten addresses).
	// Only wildcard listeners inspect the accepted socket's local IP.
	if m.localAddr != nil && len(m.localAddr.IP) > 0 && !m.localAddr.IP.IsUnspecified() {
		return m.localAddr.IP
	}
	if localTCP, ok := conn.LocalAddr().(*net.TCPAddr); ok && len(localTCP.IP) > 0 {
		return localTCP.IP
	}
	return m.localAddr.IP
}

func (m *passiveTCPMux) packetLocalAddr(local net.IP) *net.TCPAddr {
	addr := cloneTCPAddr(m.localAddr)
	if len(local) > 0 && !addr.IP.Equal(local) {
		if ip4 := local.To4(); ip4 != nil {
			local = ip4
		}
		addr.IP = append(net.IP(nil), local...)
		addr.Zone = ""
	}
	return addr
}

func normalizeTCPKeyAddr(ip net.IP) (netip.Addr, bool) {
	addr, ok := netip.AddrFromSlice(ip)
	if !ok {
		return netip.Addr{}, false
	}
	return addr.Unmap().WithZone(""), true
}

func cloneTCPAddr(src *net.TCPAddr) *net.TCPAddr {
	if src == nil {
		return nil
	}
	cloned := *src
	if src.IP != nil {
		cloned.IP = append(net.IP(nil), src.IP...)
	}
	return &cloned
}

func boolToInt(v bool) int {
	if v {
		return 1
	}
	return 0
}

func extractSTUNBindingUfrag(raw []byte) (string, bool) {
	msg := &stun.Message{Raw: raw}
	if err := msg.Decode(); err != nil {
		return "", false
	}
	if msg.Type.Method != stun.MethodBinding {
		return "", false
	}
	username, err := msg.Get(stun.AttrUsername)
	if err != nil {
		return "", false
	}
	ufrag, _, _ := strings.Cut(string(username), ":")
	if ufrag == "" {
		return "", false
	}
	return ufrag, true
}

// readStreamingPacket reads one RFC 4571 §2 length-prefixed packet from conn.
func readStreamingPacket(conn net.Conn, buf []byte) (int, error) {
	var header [rfc4571HeaderBytes]byte
	if _, err := io.ReadFull(conn, header[:]); err != nil {
		return 0, err
	}
	length := int(binary.BigEndian.Uint16(header[:]))
	if length > len(buf) {
		return length, io.ErrShortBuffer
	}
	if length == 0 {
		return 0, nil
	}
	if _, err := io.ReadFull(conn, buf[:length]); err != nil {
		return 0, err
	}
	return length, nil
}

// writeStreamingPacket writes one RFC 4571 §2 length-prefixed packet in a
// single Write call so header and payload are not split across TCP segments.
func writeStreamingPacket(conn net.Conn, payload []byte) (int, error) {
	if len(payload) > math.MaxUint16 {
		return 0, errTCPPacketTooLarge
	}
	total := rfc4571HeaderBytes + len(payload)
	var stack [tcpWriteStackBufferBytes]byte
	var frame []byte
	if total <= len(stack) {
		frame = stack[:total]
	} else {
		frame = make([]byte, total)
	}
	binary.BigEndian.PutUint16(frame[:rfc4571HeaderBytes], uint16(len(payload)))
	copy(frame[rfc4571HeaderBytes:], payload)
	n, err := conn.Write(frame)
	if err != nil {
		return 0, err
	}
	if n != total {
		return 0, io.ErrShortWrite
	}
	return len(payload), nil
}

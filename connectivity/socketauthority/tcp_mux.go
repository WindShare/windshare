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
	"syscall"
	"time"

	"github.com/pion/logging"
	"github.com/pion/stun/v4"
)

const (
	// defaultFirstStunBindTimeout bounds how long an accepted TCP socket may
	// stay idle before delivering its initial RFC 4571 STUN Binding Request.
	defaultFirstStunBindTimeout = 30 * time.Second

	// defaultMaxPendingTCPHandshakes caps concurrent accepted sockets awaiting
	// their initial STUN Binding Request per passive listener so unauthenticated
	// slowloris peers cannot exhaust goroutines or descriptors.
	defaultMaxPendingTCPHandshakes = 32

	// defaultMaxTCPSocketsPerUfrag caps concurrent accepted TCP streams attached
	// to one registered (ufrag, local IP) packet connection, leaving headroom for
	// multi-homed ICE-TCP checks while preventing per-ufrag descriptor floods.
	defaultMaxTCPSocketsPerUfrag = 32

	// defaultMaxTotalTCPSockets caps combined pending and attached TCP streams
	// owned by one passive listener across all ufrags.
	defaultMaxTotalTCPSockets = 64

	// defaultAcceptBackoffInitial and defaultAcceptBackoffMax bound retry delays
	// after transient Accept errors (such as EMFILE/ENFILE) so passive ICE-TCP
	// recovers automatically without busy-spinning or permanently dying.
	defaultAcceptBackoffInitial = 5 * time.Millisecond
	defaultAcceptBackoffMax     = 1 * time.Second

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
	errUnknownTCPUfrag       = errors.New("TCP STUN ufrag not registered on passive listener")
	errTCPConnLimitReached   = errors.New("TCP connection limit reached for ufrag")
	errUnexpectedTCPAddrType = errors.New("TCP listener address is not a TCP address")
)

type passiveTCPMuxConfig struct {
	listener             net.Listener
	localAddr            *net.TCPAddr
	firstStunTimeout     time.Duration
	readQueueCapacity    int
	maxPendingHandshakes int
	maxSocketsPerUfrag   int
	maxTotalSockets      int
	acceptBackoffInitial time.Duration
	acceptBackoffMax     time.Duration
	now                  func() time.Time
	// waitBackoff blocks for up to d or until closed closes, returning false
	// when closed interrupts the wait. Injectable for deterministic tests.
	waitBackoff func(d time.Duration, closed <-chan struct{}) bool
	logger      logging.LeveledLogger
}

type tcpConnKey struct {
	ufrag string
	local netip.Addr
}

// passiveTCPMux multiplexes inbound RFC 6544 passive ICE-TCP connections on one
// bound listener into already-registered per-ufrag net.PacketConns.
//
// Connections carrying an unregistered ufrag are rejected immediately: in
// WindShare's trickle ICE flow, pion/ice registers the local ufrag via
// GetConnByUfrag before advertising any passive or mapped TCP candidate, so
// rejecting unknown ufrags eliminates unauthenticated state and buffer growth
// by construction.
//
// Lock order: mu -> tcpPacketConn.mu. Neither lock is ever held across blocking
// socket I/O, packetConn teardown, or WaitGroup joins, and handleConn checks
// closed under mu before attaching to any packet connection so Close always
// drains deterministically without waiting for STUN timeouts or accept backoff.
type passiveTCPMux struct {
	listener             net.Listener
	localAddr            *net.TCPAddr
	firstStunTimeout     time.Duration
	readQueueCapacity    int
	maxPendingHandshakes int
	maxSocketsPerUfrag   int
	maxTotalSockets      int
	acceptBackoffInitial time.Duration
	acceptBackoffMax     time.Duration
	now                  func() time.Time
	waitBackoff          func(d time.Duration, closed <-chan struct{}) bool
	logger               logging.LeveledLogger

	mu            sync.Mutex
	closed        bool
	closedCh      chan struct{}
	pending       map[net.Conn]struct{}
	activeSockets int
	conns         map[tcpConnKey]*tcpPacketConn
	closeDone     chan struct{}
	closeErr      error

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
	if cfg.readQueueCapacity <= 0 {
		cfg.readQueueCapacity = tcpMuxReadQueueCapacity
	}
	if cfg.maxPendingHandshakes <= 0 {
		cfg.maxPendingHandshakes = defaultMaxPendingTCPHandshakes
	}
	if cfg.maxSocketsPerUfrag <= 0 {
		cfg.maxSocketsPerUfrag = defaultMaxTCPSocketsPerUfrag
	}
	if cfg.maxTotalSockets <= 0 {
		cfg.maxTotalSockets = defaultMaxTotalTCPSockets
	}
	if cfg.acceptBackoffInitial <= 0 {
		cfg.acceptBackoffInitial = defaultAcceptBackoffInitial
	}
	if cfg.acceptBackoffMax <= 0 {
		cfg.acceptBackoffMax = defaultAcceptBackoffMax
	}
	if cfg.acceptBackoffMax < cfg.acceptBackoffInitial {
		cfg.acceptBackoffMax = cfg.acceptBackoffInitial
	}
	if cfg.now == nil {
		cfg.now = time.Now
	}
	if cfg.waitBackoff == nil {
		cfg.waitBackoff = waitTimerOrClosed
	}
	if cfg.logger == nil {
		cfg.logger = logging.NewDefaultLoggerFactory().NewLogger("ice")
	}

	m := &passiveTCPMux{
		listener:             cfg.listener,
		localAddr:            frozenAddr,
		firstStunTimeout:     cfg.firstStunTimeout,
		readQueueCapacity:    cfg.readQueueCapacity,
		maxPendingHandshakes: cfg.maxPendingHandshakes,
		maxSocketsPerUfrag:   cfg.maxSocketsPerUfrag,
		maxTotalSockets:      cfg.maxTotalSockets,
		acceptBackoffInitial: cfg.acceptBackoffInitial,
		acceptBackoffMax:     cfg.acceptBackoffMax,
		now:                  cfg.now,
		waitBackoff:          cfg.waitBackoff,
		logger:               cfg.logger,
		closedCh:             make(chan struct{}),
		pending:              make(map[net.Conn]struct{}),
		conns:                make(map[tcpConnKey]*tcpPacketConn),
		closeDone:            make(chan struct{}),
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
	var backoff time.Duration
	for {
		conn, err := m.listener.Accept()
		if err != nil {
			if m.isClosed() || isPermanentAcceptError(err) {
				m.logger.Debugf("passive ICE-TCP accept stopped on %s: %v", m.localAddr, err)
				return
			}
			if backoff == 0 {
				backoff = m.acceptBackoffInitial
				m.logger.Warnf("passive ICE-TCP accept transient error on %s (retrying in %v): %v", m.localAddr, backoff, err)
			} else {
				backoff = min(backoff*2, m.acceptBackoffMax)
				m.logger.Debugf("passive ICE-TCP accept transient error on %s (retrying in %v): %v", m.localAddr, backoff, err)
			}
			if !m.waitBackoff(backoff, m.closedCh) {
				m.logger.Debugf("passive ICE-TCP accept canceled during backoff on %s", m.localAddr)
				return
			}
			continue
		}
		if backoff > 0 {
			m.logger.Infof("passive ICE-TCP accept recovered on %s after transient error", m.localAddr)
			backoff = 0
		}
		m.mu.Lock()
		if m.closed {
			m.mu.Unlock()
			_ = conn.Close()
			return
		}
		if len(m.pending) >= m.maxPendingHandshakes || len(m.pending)+m.activeSockets >= m.maxTotalSockets {
			pendingCount := len(m.pending)
			activeCount := m.activeSockets
			m.mu.Unlock()
			m.logger.Debugf(
				"passive ICE-TCP admission rejected on %s from %v (pending=%d/%d total=%d/%d)",
				m.localAddr, conn.RemoteAddr(), pendingCount, m.maxPendingHandshakes, pendingCount+activeCount, m.maxTotalSockets,
			)
			_ = conn.Close()
			continue
		}
		m.pending[conn] = struct{}{}
		m.wg.Add(1)
		m.mu.Unlock()

		go m.handleConn(conn)
	}
}

func (m *passiveTCPMux) isClosed() bool {
	select {
	case <-m.closedCh:
		return true
	default:
		return false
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

	ufrag, ok := extractSTUNBindingRequestUfrag(initialBuf[:n])
	if !ok {
		m.logger.Debugf("passive ICE-TCP rejected invalid initial STUN binding request on %s from %v", m.localAddr, conn.RemoteAddr())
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

	// Atomically move conn from pending into an already-registered packet
	// connection while checking closed under mu, eliminating both the
	// post-Close zombie window and unauthenticated pre-registration state.
	m.mu.Lock()
	delete(m.pending, conn)
	if m.closed {
		m.mu.Unlock()
		_ = conn.Close()
		return
	}
	key := tcpConnKey{ufrag: ufrag, local: localKey}
	pc, attached, attachErr := m.attachAcceptedLocked(key, conn, remoteAddr)
	if attachErr == nil {
		m.activeSockets++
	}
	m.mu.Unlock()

	if attachErr != nil {
		m.logger.Debugf("passive ICE-TCP attach rejected on %s from %s: %v", m.localAddr, remoteAddr, attachErr)
		_ = conn.Close()
		return
	}
	defer func() {
		m.mu.Lock()
		m.activeSockets--
		m.mu.Unlock()
	}()
	firstPacket := append([]byte(nil), initialBuf[:n]...)
	pc.serveConn(attached, firstPacket)
}

func (m *passiveTCPMux) attachAcceptedLocked(
	key tcpConnKey,
	conn net.Conn,
	remoteAddr net.Addr,
) (*tcpPacketConn, *framedTCPConn, error) {
	existing := m.conns[key]
	if existing == nil {
		return nil, nil, errUnknownTCPUfrag
	}
	attached, err := existing.attachConn(conn, remoteAddr)
	if err == nil {
		return existing, attached, nil
	}
	if errors.Is(err, io.ErrClosedPipe) {
		// Existing entry closed concurrently before its onClose detached it.
		delete(m.conns, key)
		return nil, nil, errUnknownTCPUfrag
	}
	return nil, nil, err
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
	if pc != nil && !pc.retainHandle() {
		// Entry closed concurrently before onClose detached it; replace with a fresh one.
		delete(m.conns, key)
		pc = nil
	}
	if pc == nil {
		pc = m.newPacketConnLocked(key, localIP)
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
	close(m.closedCh)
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

func (m *passiveTCPMux) newPacketConnLocked(key tcpConnKey, localIP net.IP) *tcpPacketConn {
	return newTCPPacketConn(tcpPacketConnConfig{
		localAddr:     m.packetLocalAddr(localIP),
		queueCapacity: m.readQueueCapacity,
		maxConns:      m.maxSocketsPerUfrag,
		now:           m.now,
		logger:        m.logger,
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

func waitTimerOrClosed(d time.Duration, closed <-chan struct{}) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-closed:
		return false
	case <-timer.C:
		return true
	}
}

func isPermanentAcceptError(err error) bool {
	return errors.Is(err, net.ErrClosed) ||
		errors.Is(err, io.EOF) ||
		errors.Is(err, syscall.EBADF) ||
		errors.Is(err, syscall.EINVAL)
}

// extractSTUNBindingRequestUfrag validates the initial RFC 6544 passive ICE-TCP
// frame as a STUN Binding Request carrying a non-empty local:remote USERNAME
// (RFC 8445 §7.2.2) so non-request Binding traffic or malformed usernames fail
// closed before attaching a socket to a registered ufrag.
func extractSTUNBindingRequestUfrag(raw []byte) (string, bool) {
	msg := &stun.Message{Raw: raw}
	if err := msg.Decode(); err != nil {
		return "", false
	}
	if msg.Type != stun.BindingRequest {
		return "", false
	}
	username, err := msg.Get(stun.AttrUsername)
	if err != nil {
		return "", false
	}
	local, remote, ok := strings.Cut(string(username), ":")
	if !ok || local == "" || remote == "" || strings.Contains(remote, ":") {
		return "", false
	}
	return local, true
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
// It reports desynced=true whenever a partial frame entered the byte stream
// (n > 0 && n != total), because RFC 4571 has no resync marker and any further
// write on that TCP stream would corrupt framing permanently.
func writeStreamingPacket(conn net.Conn, payload []byte) (written int, desynced bool, err error) {
	if len(payload) > math.MaxUint16 {
		return 0, false, errTCPPacketTooLarge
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
	if n > 0 && n != total {
		if err == nil {
			err = io.ErrShortWrite
		}
		return 0, true, err
	}
	if err != nil {
		return 0, false, err
	}
	if n != total {
		return 0, false, io.ErrShortWrite
	}
	return len(payload), false, nil
}

package socketauthority

import (
	"errors"
	"log/slog"
	"net"
	"net/netip"

	"github.com/pion/ice/v4"
)

var (
	_ ice.TCPMux         = (*TCPMux)(nil)
	_ ice.AllConnsGetter = (*TCPMux)(nil)
)

type tcpEndpoint struct {
	address netip.AddrPort
	mux     *passiveTCPMux
}

// TCPMux preserves exact local interface/listener affinity.
type TCPMux struct{ endpoints []tcpEndpoint }

func (m *TCPMux) GetConnByUfrag(ufrag string, isIPv6 bool, local net.IP) (net.PacketConn, error) {
	conns, err := m.GetAllConns(ufrag, isIPv6, local)
	if err != nil {
		return nil, err
	}
	return conns[0], nil
}
func (m *TCPMux) GetAllConns(ufrag string, isIPv6 bool, local net.IP) ([]net.PacketConn, error) {
	if m == nil {
		return nil, ErrInvalid
	}
	for _, endpoint := range m.endpoints {
		if endpoint.address.Addr().Is6() == isIPv6 && net.IP(endpoint.address.Addr().AsSlice()).Equal(local) {
			conn, err := endpoint.mux.GetConnByUfrag(ufrag, isIPv6, local)
			if err != nil {
				return nil, err
			}
			return []net.PacketConn{conn}, nil
		}
	}
	return nil, ErrInvalid
}
func (m *TCPMux) RemoveConnByUfrag(ufrag string) {
	if m == nil {
		return
	}
	for _, endpoint := range m.endpoints {
		endpoint.mux.RemoveConnByUfrag(ufrag)
	}
}
func (m *TCPMux) Close() error {
	if m == nil {
		return nil
	}
	var err error
	for _, endpoint := range m.endpoints {
		err = errors.Join(err, endpoint.mux.Close())
	}
	return err
}
func (entry *pathSockets) tcpCount() int {
	if entry.tcp == nil {
		return 0
	}
	return len(entry.tcp.endpoints)
}
func (entry *pathSockets) close() error { return errors.Join(entry.mux.Close(), entry.tcp.Close()) }

// PrepareTCP is best effort within the UDP address set. Partial failure leaves
// usable listeners available to ICE. Only a completely unavailable set returns
// an error, and a later preparation can fill holes without changing live ports.
func (l *Lease) PrepareTCP() error {
	if l == nil {
		return ErrInvalid
	}
	a := l.authority
	a.mu.Lock()
	defer a.mu.Unlock()
	if err := l.unavailableLocked(); err != nil {
		return err
	}
	entry := l.entry
	if entry.owner != nil {
		return ErrActive
	}
	primaries, hostOnly := entry.missingTCP()
	if primaries == 0 && !hostOnly {
		return nil
	}

	// Initial admission budgets the entire primary set. A warm path can fill
	// fewer holes without giving up its working listeners.
	free, allowHostOnly := a.tcpBudgetLocked(entry, primaries, hostOnly)
	if entry.tcp == nil && free < max(1, primaries) {
		return a.tcpCapacityLocked(max(1, primaries))
	}

	added := 0
	var causes []error
	for i := range entry.bindings {
		if added >= free {
			break
		}
		b := &entry.bindings[i]
		if !b.needsTCP() || (b.hostOnly && !allowHostOnly) {
			continue
		}
		b.tcp, b.tcpErr = a.listenTCP(b.source)
		if b.tcpErr != nil {
			slog.Debug("tcp_bind_skipped", "generation", entry.key.generation, "path", entry.key.path,
				"source", b.source, "host_only", b.hostOnly, "error", b.tcpErr)
			causes = append(causes, b.tcpErr)
			continue
		}
		added++
	}
	if added > 0 {
		entry.publishTCP()
		a.tcpCount += added
	}
	if entry.tcp == nil {
		return errors.Join(causes...)
	}
	return nil
}

func (b *addressBinding) needsTCP() bool { return b.udp.mux != nil && b.tcp.mux == nil }

func (entry *pathSockets) missingTCP() (primary int, hostOnly bool) {
	for i := range entry.bindings {
		b := &entry.bindings[i]
		if !b.needsTCP() {
			continue
		}
		if b.hostOnly {
			hostOnly = true
		} else {
			primary++
		}
	}
	return primary, hostOnly
}

// Ordinary paths can use the essential reserve even on retry. A LAN listener
// needs spare capacity unless it is the only UDP address that could bind.
func (a *Authority) tcpBudgetLocked(entry *pathSockets, primaries int, hostOnly bool) (free int, allowHostOnly bool) {
	free = a.config.TCPCapacity - a.tcpCount
	if !entry.optional && !hostOnly {
		return free, false
	}
	surplus := free - a.reserveAgainstExplorationLocked()
	if entry.optional {
		free = surplus
	}
	return free, entry.primaryUDPCount() == 0 || surplus > primaries
}

func (a *Authority) listenTCP(ip netip.Addr) (tcpEndpoint, error) {
	network := "tcp4"
	if ip.Is6() {
		network = "tcp6"
	}
	listener, err := a.config.ListenTCP(network, net.JoinHostPort(ip.String(), "0"))
	if err != nil {
		return tcpEndpoint{}, err
	}
	addr, ok := listener.Addr().(*net.TCPAddr)
	if !ok {
		_ = listener.Close()
		return tcpEndpoint{}, errUnexpectedTCPAddrType
	}
	mux, err := newPassiveTCPMux(passiveTCPMuxConfig{listener: listener, localAddr: addr})
	if err != nil {
		_ = listener.Close()
		return tcpEndpoint{}, err
	}
	return tcpEndpoint{address: addr.AddrPort(), mux: mux}, nil
}

func (l *Lease) TCPEndpoints() []netip.AddrPort {
	a := l.authority
	a.mu.Lock()
	defer a.mu.Unlock()
	if l.entry.tcp == nil {
		return nil
	}
	return tcpAddresses(l.entry.tcp.endpoints)
}

func tcpAddresses(endpoints []tcpEndpoint) []netip.AddrPort {
	addresses := make([]netip.AddrPort, len(endpoints))
	for i, endpoint := range endpoints {
		addresses[i] = endpoint.address
	}
	return addresses
}

// TCP returns an immutable listener snapshot. A successful bind publishes
// a new snapshot. Only the current ICE owner may use its listeners.
func (l *Lease) TCP() *TCPMux {
	a := l.authority
	a.mu.Lock()
	defer a.mu.Unlock()
	return l.entry.tcp
}

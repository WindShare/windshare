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

// Key by the requested IP, since a listener can rewrite a numeric IPv6 zone.
type tcpBinding struct {
	endpoint tcpEndpoint
	err      error
}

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

// PrepareTCP returns nil whenever ICE can use at least one listener.
// BindFailures retains diagnostics from individual addresses.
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
	if entry.owner != iceUnclaimed {
		return ErrActive
	}
	if entry.tcpCount() == len(entry.mux.endpoints) {
		return nil
	}
	plan := entry.bound
	free, spare := a.tcpBudgetLocked(entry, len(plan.Primary))
	if entry.tcp == nil && free < plan.admissionCost() {
		return a.tcpCapacityLocked(plan.admissionCost())
	}
	if free <= 0 {
		return nil
	}
	if entry.tcpBindings == nil {
		entry.tcpBindings = make(map[netip.Addr]tcpBinding, len(entry.mux.endpoints))
	}
	addresses := plan.addresses()
	added := 0
	var causes []error
	for _, ip := range addresses {
		if added == free {
			break
		}
		if entry.tcpBindings[ip].endpoint.mux != nil || (ip == plan.HostOnly && !spare) {
			continue
		}
		endpoint, err := a.listenTCP(ip)
		entry.tcpBindings[ip] = tcpBinding{endpoint: endpoint, err: err}
		if err != nil {
			slog.Debug("tcp_bind_skipped", "generation", entry.key.generation, "path", entry.key.path,
				"source", ip, "host_only", ip == plan.HostOnly, "error", err)
			causes = append(causes, err)
			continue
		}
		added++
	}
	if added > 0 {
		// Republish membership in request order without touching old ICE
		// snapshots or the physical listeners behind gateway mappings.
		next := &TCPMux{endpoints: make([]tcpEndpoint, 0, entry.tcpCount()+added)}
		for _, ip := range addresses {
			if endpoint := entry.tcpBindings[ip].endpoint; endpoint.mux != nil {
				next.endpoints = append(next.endpoints, endpoint)
			}
		}
		entry.tcp = next
		a.tcpCount += added
	}
	if entry.tcp == nil {
		return errors.Join(causes...)
	}
	return nil
}

// The essential reserve is for ordinary paths, including retries. A spare
// LAN listener must leave room for missing primaries even if a bind fails.
func (a *Authority) tcpBudgetLocked(entry *pathSockets, primaries int) (free int, allowHostOnly bool) {
	free = a.config.TCPCapacity - a.tcpCount
	if !entry.optional && !entry.bound.HostOnly.IsValid() {
		return free, false
	}
	surplus := free - a.essentialReserveLocked()
	if entry.optional {
		free = surplus
	}
	return free, primaries == 0 || surplus > primaries-entry.tcpCount()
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

// TCP returns the frozen listener set only while an ICE owner holds Claim.
func (l *Lease) TCP() *TCPMux {
	a := l.authority
	a.mu.Lock()
	defer a.mu.Unlock()
	return l.entry.tcp
}

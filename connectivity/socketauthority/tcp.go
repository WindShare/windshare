package socketauthority

import (
	"errors"
	"log/slog"
	"net"
	"net/netip"
	"slices"

	"github.com/pion/ice/v4"
)

var (
	_ ice.TCPMux         = (*TCPMux)(nil)
	_ ice.AllConnsGetter = (*TCPMux)(nil)
)

type tcpEndpoint struct {
	// A listener can report an interface name for a numeric IPv6 zone.
	source  netip.Addr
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

// PrepareTCP allocates passive listeners within the active UDP address set.
// Listeners draw from an independent TCP capacity pool so they can never starve
// mandatory UDP paths; optional paths additionally leave room for one essential
// path's TCP listeners.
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
	if l.entry.owner != iceUnclaimed {
		return ErrActive
	}
	if l.entry.tcp != nil {
		a.recoverTCPLocked(l.entry)
		return nil
	}
	plan := l.entry.bound
	free := a.config.TCPCapacity - a.tcpCount
	if l.entry.optional {
		free -= max(plan.admissionCost(), a.essentialReserveLocked())
	} else if plan.HostOnly.IsValid() && free > plan.admissionCost() {
		free = max(plan.admissionCost(), free-a.essentialReserveLocked())
	}
	if free < plan.admissionCost() {
		return a.tcpCapacityLocked(plan.admissionCost())
	}
	// TCP must stay within the published UDP address set. Retain healthy
	// listeners when the extra host candidate cannot bind.
	allocated := &TCPMux{}
	for i, address := range plan.within(free) {
		endpoint, err := a.listenTCP(address)
		if err != nil {
			if i >= plan.admissionCost() {
				slog.Debug("host_only_bind_skipped", "generation", l.GenerationID(), "path", l.PathID(), "network", "tcp", "error", err)
				continue
			}
			_ = allocated.Close()
			return err
		}
		allocated.endpoints = append(allocated.endpoints, endpoint)
	}
	l.entry.tcp = allocated
	a.tcpCount += len(allocated.endpoints)
	return nil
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
	return tcpEndpoint{source: ip, address: addr.AddrPort(), mux: mux}, nil
}

// UDP recovery can add sources between ICE claims. A failed extension must
// leave existing TCP listeners and their mappings usable.
func (a *Authority) recoverTCPLocked(entry *pathSockets) {
	if len(entry.primaryTCP()) == len(entry.bound.Primary) {
		return
	}
	free := a.config.TCPCapacity - a.tcpCount - a.essentialReserveLocked()
	at := 0
	endpoints := entry.tcp.endpoints
	for _, ip := range entry.bound.Primary {
		if free <= 0 {
			break
		}
		if at < len(endpoints) && endpoints[at].source == ip {
			at++
			continue
		}
		endpoint, err := a.listenTCP(ip)
		if err != nil {
			slog.Debug("tcp_recovery_skipped", "generation", entry.key.generation, "path", entry.key.path, "error", err)
			continue
		}
		if len(endpoints) == entry.tcpCount() {
			endpoints = slices.Clone(endpoints)
		}
		endpoints = slices.Insert(endpoints, at, endpoint)
		a.tcpCount++
		free--
		at++
	}
	if len(endpoints) != entry.tcpCount() {
		entry.tcp = &TCPMux{endpoints: endpoints}
	}
}

func (entry *pathSockets) primaryTCP() []tcpEndpoint {
	if entry.tcp == nil {
		return nil
	}
	endpoints := entry.tcp.endpoints
	if n := len(endpoints); n > 0 && endpoints[n-1].source == entry.bound.HostOnly {
		return endpoints[:n-1]
	}
	return endpoints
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

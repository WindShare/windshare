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
	// Reuse the listeners actually bound on the first attempt.
	if l.entry.tcp != nil {
		return nil
	}
	plan := l.entry.plan
	free := a.config.TCPCapacity - a.tcpCount
	if l.entry.optional {
		free -= max(plan.required(), a.essentialReserveLocked())
	} else if plan.HostOnly.IsValid() && free > plan.required() {
		free = max(plan.required(), free-a.essentialReserveLocked())
	}
	if free < plan.required() {
		return a.tcpCapacityLocked(plan.required())
	}
	// TCP must stay within the published UDP address set. Retain healthy
	// listeners when the extra host candidate cannot bind.
	allocated := &TCPMux{}
	for i, address := range plan.within(min(free, len(l.entry.mux.endpoints))) {
		network := "tcp4"
		if address.Is6() {
			network = "tcp6"
		}
		listener, err := a.config.ListenTCP(network, net.JoinHostPort(address.String(), "0"))
		if err != nil {
			if i >= plan.required() {
				slog.Debug("host_only_bind_skipped", "generation", l.GenerationID(), "path", l.PathID(), "network", network, "error", err)
				continue
			}
			_ = allocated.Close()
			return err
		}
		tcpAddr, ok := listener.Addr().(*net.TCPAddr)
		if !ok {
			_ = listener.Close()
			_ = allocated.Close()
			return errUnexpectedTCPAddrType
		}
		mux, err := newPassiveTCPMux(passiveTCPMuxConfig{listener: listener, localAddr: tcpAddr})
		if err != nil {
			_ = listener.Close()
			_ = allocated.Close()
			return err
		}
		allocated.endpoints = append(allocated.endpoints, tcpEndpoint{address: tcpAddr.AddrPort(), mux: mux})
	}
	l.entry.tcp = allocated
	a.tcpCount += len(allocated.endpoints)
	return nil
}
func (l *Lease) TCPEndpoints() []netip.AddrPort {
	a := l.authority
	a.mu.Lock()
	defer a.mu.Unlock()
	var endpoints []netip.AddrPort
	if l.entry.tcp != nil {
		for _, endpoint := range l.entry.tcp.endpoints {
			endpoints = append(endpoints, endpoint.address)
		}
	}
	return endpoints
}

// TCP returns the frozen listener set only while an ICE owner holds Claim.
func (l *Lease) TCP() *TCPMux {
	a := l.authority
	a.mu.Lock()
	defer a.mu.Unlock()
	return l.entry.tcp
}

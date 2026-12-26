package socketauthority

import (
	"errors"
	"net"
	"net/netip"
	"slices"
	"testing"
)

func TestPartialUDPBindPreservesPlanAndCapacity(t *testing.T) {
	lan := netip.MustParseAddr("127.0.0.1")
	tunnel := netip.MustParseAddr("2001:db8::2")
	plan := AddressPlan{Primary: []netip.Addr{tunnel, lan}}
	var calls, healthyBinds int
	a := New(Config{
		UDPCapacity: 4, TCPCapacity: 4,
		ListenPacket: func(network, address string) (net.PacketConn, error) {
			calls++
			if network == "udp6" {
				return nil, errors.New("tunnel address disappeared")
			}
			healthyBinds++
			return net.ListenPacket(network, address)
		},
		ListenTCP: func(network, address string) (net.Listener, error) {
			if network == "tcp6" {
				return nil, errors.New("attempted TCP on an unbound UDP address")
			}
			return net.Listen(network, address)
		},
	})
	defer a.Close()
	session, path := [16]byte{1}, [16]byte{2}
	req, err := a.Request(session, 1, path, plan)
	if err != nil {
		t.Fatal(err)
	}
	res, err := req.ReserveOptional()
	if err != nil {
		t.Fatal(err)
	}
	if a.udpReserved != 2 || calls != 0 {
		t.Fatalf("admission reserved=%d binds=%d", a.udpReserved, calls)
	}
	lease, err := res.Activate(netip.Addr{})
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()
	if err := lease.PrepareTCP(); err != nil {
		t.Fatal(err)
	}
	udp, tcp := lease.PrimaryEndpoints()
	if len(udp) != 1 || len(tcp) != 1 || udp[0].Addr() != lan || tcp[0].Addr() != lan ||
		a.udpReserved != 0 || a.udpCount != 1 || a.tcpCount != 1 {
		t.Fatalf("udp=%v tcp=%v reserved=%d used=%d/%d", udp, tcp, a.udpReserved, a.udpCount, a.tcpCount)
	}

	// A retry must repeat the request, even when only a subset bound.
	if _, err := a.Acquire(session, 1, path, []netip.Addr{lan}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("accepted a changed request: %v", err)
	}
	retry, err := req.Reserve()
	if err != nil {
		t.Fatal(err)
	}
	same, err := retry.Activate(netip.Addr{})
	if err != nil {
		t.Fatal(err)
	}
	defer same.Close()
	if !lease.SameAllocation(same) || healthyBinds != 1 {
		t.Fatalf("partial lease replaced, binds=%d", calls)
	}
	direct, err := a.AcquirePlan(session, 1, path, plan)
	if err != nil {
		t.Fatal(err)
	}
	defer direct.Close()
	if !direct.SameAllocation(lease) || healthyBinds != 1 {
		t.Fatal("direct acquire lost the warm sockets")
	}

	// One extra path fits. Its spare must leave both slots available
	// in case the new receiver can use the tunnel as well as the LAN.
	next := socketRequest(t, a, 3)
	optional, err := next.ReserveOptional()
	if err != nil {
		t.Fatal(err)
	}
	extra, err := optional.Activate(netip.MustParseAddr("127.0.0.2"))
	if err != nil {
		t.Fatal(err)
	}
	defer extra.Close()
	if healthyBinds != 2 || extra.HostOnly().IsValid() {
		t.Fatalf("standby consumed essential capacity, binds=%d", calls)
	}
	essential, err := a.Request(session, 1, [16]byte{4}, plan)
	if err != nil {
		t.Fatal(err)
	}
	permit, err := essential.Reserve()
	if err != nil {
		t.Fatal(err)
	}
	permit.Close()
}

func TestRecoveryRespectsReservationsClaimsAndListenerIdentity(t *testing.T) {
	first := netip.MustParseAddr("127.0.0.1")
	second := netip.MustParseAddr("127.0.0.2")
	standby := netip.MustParseAddr("127.0.0.3")
	plan := AddressPlan{Primary: []netip.Addr{first, second}, HostOnly: standby}
	firstAddr := netip.AddrPortFrom(first, 0).String()
	failUDP, failTCP := true, true
	// Bind distinct ports on one loopback address. macOS hosts need not
	// have the other two loopback aliases configured.
	a := New(Config{
		UDPCapacity: 3, TCPCapacity: 3,
		ListenPacket: func(network, address string) (net.PacketConn, error) {
			if address == firstAddr && failUDP {
				return nil, errors.New("temporarily unavailable")
			}
			return net.ListenPacket(network, firstAddr)
		},
		ListenTCP: func(network, address string) (net.Listener, error) {
			if address == firstAddr && failTCP {
				return nil, errors.New("listener unavailable")
			}
			return net.Listen(network, firstAddr)
		},
	})
	defer a.Close()
	req, err := a.Request([16]byte{1}, 1, [16]byte{1}, plan)
	if err != nil {
		t.Fatal(err)
	}
	reserve := func() *Reservation {
		r, err := req.Reserve()
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	activate := func(r *Reservation) *Lease {
		l, err := r.Activate(standby)
		if err != nil {
			t.Fatal(err)
		}
		return l
	}
	lease := activate(reserve())
	defer lease.Close()
	if err := lease.PrepareTCP(); err != nil {
		t.Fatal(err)
	}
	oldUDP, oldTCP := lease.Endpoints(), lease.TCPEndpoints()
	failUDP = false
	blocker, err := socketRequest(t, a, 2).Reserve()
	if err != nil {
		t.Fatal(err)
	}
	_ = activate(reserve()).Close()
	if a.udpCount != 2 || a.udpReserved != 1 {
		t.Fatal("retry consumed another path's reservation")
	}
	blocker.Close()
	waiting := reserve()
	mux, release, err := lease.Claim()
	if err != nil {
		t.Fatal(err)
	}
	_ = activate(waiting).Close()
	if !slices.Equal(lease.Endpoints(), oldUDP) {
		t.Fatal("activation changed a claimed mux")
	}
	release()
	_ = activate(reserve()).Close()
	udpFailures, _ := lease.BindFailures()
	if len(mux.GetListenAddresses()) != 2 || !slices.Equal(lease.Endpoints()[1:], oldUDP) ||
		!slices.Equal(lease.PrimaryAddresses(), plan.Primary) || len(udpFailures) != 0 {
		t.Fatalf("recovery lost order or warm ports: %v", lease.Endpoints())
	}
	if err := lease.PrepareTCP(); err != nil {
		t.Fatal(err)
	}
	udp, tcp := lease.PrimaryEndpoints()
	_, tcpFailures := lease.BindFailures()
	if len(tcpFailures) != 1 || tcpFailures[0].Address != first {
		t.Fatalf("missing TCP failure for recovered UDP source: %+v", tcpFailures)
	}
	if len(udp) != 2 || len(tcp) != 1 || tcp[0] != oldTCP[0] || !slices.Equal(lease.TCPEndpoints(), oldTCP) {
		t.Fatalf("standby promoted or healthy listener lost: %v/%v", udp, tcp)
	}
	failTCP = false
	if err := lease.PrepareTCP(); err != nil {
		t.Fatal(err)
	}
	_, tcp = lease.PrimaryEndpoints()
	if _, failed := lease.BindFailures(); len(failed) != 0 {
		t.Fatalf("stale TCP failure after recovery: %+v", failed)
	}
	if len(tcp) != 2 || tcp[0].Addr() != first || !slices.Equal(lease.TCPEndpoints()[1:], oldTCP) {
		t.Fatalf("listener recovery lost order or warm ports: %v", lease.TCPEndpoints())
	}
	if err := lease.Close(); err != nil || a.udpCount != 0 || a.tcpCount != 0 {
		t.Fatalf("recovered sockets leaked: %v, UDP=%d TCP=%d", err, a.udpCount, a.tcpCount)
	}
}

func TestUDPBindFallbackKeepsHostOnlyOutOfDiscovery(t *testing.T) {
	lan := netip.MustParseAddr("127.0.0.1")
	plan := AddressPlan{Primary: []netip.Addr{netip.MustParseAddr("2001:db8::2")}, HostOnly: lan}
	a := New(Config{UDPCapacity: 1, ListenPacket: func(network, address string) (net.PacketConn, error) {
		if network == "udp6" {
			return nil, errors.New("tunnel address disappeared")
		}
		return net.ListenPacket(network, address)
	}})
	defer a.Close()
	lease, err := a.AcquirePlan([16]byte{1}, 1, [16]byte{1}, plan)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()
	if err := lease.PrepareTCP(); err != nil {
		t.Fatal(err)
	}
	udp, tcp := lease.PrimaryEndpoints()
	if lease.HostOnly() != lan || len(udp)+len(tcp) != 0 || len(lease.Endpoints()) != 1 || len(lease.TCPEndpoints()) != 1 {
		t.Fatalf("fallback host=%v public endpoints=%v/%v", lease.HostOnly(), udp, tcp)
	}
}

func TestAllUDPBindFailuresReturnCausesWithoutPublishing(t *testing.T) {
	v4, v6 := errors.New("IPv4 unavailable"), errors.New("IPv6 unavailable")
	a := New(Config{ListenPacket: func(network, _ string) (net.PacketConn, error) {
		if network == "udp6" {
			return nil, v6
		}
		return nil, v4
	}})
	defer a.Close()
	lease, err := a.Acquire([16]byte{1}, 1, [16]byte{1}, []netip.Addr{netip.MustParseAddr("192.0.2.1"), netip.MustParseAddr("2001:db8::2")})
	if !errors.Is(err, v4) || !errors.Is(err, v6) || lease != nil || a.udpCount != 0 || len(a.entries) != 0 {
		t.Fatalf("all failed: err=%v lease=%v used=%d entries=%d", err, lease, a.udpCount, len(a.entries))
	}
}

func TestInterleavedBindRecoveryKeepsSourceIdentity(t *testing.T) {
	a := netip.MustParseAddr("192.0.2.1")
	b := netip.MustParseAddr("192.0.2.2")
	c := netip.MustParseAddr("192.0.2.3")
	lan := netip.MustParseAddr("192.0.2.4")
	plan := AddressPlan{Primary: []netip.Addr{a, b, c}, HostOnly: lan}
	unavailable := errors.New("temporarily unavailable")
	blockUDP := map[netip.Addr]bool{a: true, c: true}
	blockTCP := map[netip.Addr]bool{b: true}
	authority := New(Config{
		ListenPacket: func(_, address string) (net.PacketConn, error) {
			ip := netip.MustParseAddrPort(address).Addr()
			if blockUDP[ip] {
				return nil, unavailable
			}
			return listenAddressedUDP(ip)
		},
		ListenTCP: func(_, address string) (net.Listener, error) {
			ip := netip.MustParseAddrPort(address).Addr()
			if blockUDP[ip] {
				t.Fatalf("TCP attempted before UDP succeeded on %v", ip)
			}
			if blockTCP[ip] {
				return nil, unavailable
			}
			return listenAddressedTCP(ip)
		},
	})
	t.Cleanup(func() { _ = authority.Close() })
	attempt := func() *Lease {
		t.Helper()
		lease, err := authority.AcquirePlan([16]byte{1}, 1, [16]byte{2}, plan)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = lease.Close() })
		if err := lease.PrepareTCP(); err != nil {
			t.Fatal(err)
		}
		return lease
	}
	lease := attempt()
	oldUDP, oldTCP := lease.Endpoints(), lease.TCPEndpoints()
	if len(oldUDP) != 2 || len(oldTCP) != 1 || oldTCP[0].Addr() != lan {
		t.Fatalf("unexpected initial sockets: %v %v", oldUDP, oldTCP)
	}
	delete(blockUDP, c)
	middle := attempt()
	udp, tcp := middle.PrimaryEndpoints()
	udpFailed, tcpFailed := middle.BindFailures()
	if len(udpFailed) != 1 || udpFailed[0].Address != a || len(tcpFailed) != 1 || tcpFailed[0].Address != b ||
		len(udp) != 2 || udp[0] != oldUDP[0] || udp[1].Addr() != c || len(tcp) != 1 || tcp[0].Addr() != c {
		t.Fatalf("mixed recovery: %v %v, failures %v %v", udp, tcp, udpFailed, tcpFailed)
	}
	mux, release, err := middle.Claim()
	if err != nil {
		t.Fatal(err)
	}
	tcpMux := middle.TCP()
	release()
	delete(blockUDP, a)
	delete(blockTCP, b)
	last := attempt()
	lastUDP, lastTCP := last.Endpoints(), last.TCPEndpoints()
	if !slices.Equal(last.PrimaryAddresses(), plan.Primary) || len(lastUDP) != 4 || len(lastTCP) != 4 ||
		!slices.Equal(lastUDP[1:], []netip.AddrPort{oldUDP[0], udp[1], oldUDP[1]}) ||
		lastTCP[0].Addr() != a || lastTCP[1].Addr() != b || lastTCP[2] != tcp[0] || lastTCP[3] != oldTCP[0] {
		t.Fatalf("lost port or request priority: %v %v", lastUDP, lastTCP)
	}
	if len(mux.GetListenAddresses()) != 3 || len(tcpMux.endpoints) != 2 || tcpMux.endpoints[0].address != tcp[0] {
		t.Fatal("recovery changed a published mux")
	}
}

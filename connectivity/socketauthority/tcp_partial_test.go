package socketauthority

import (
	"errors"
	"net"
	"net/netip"
	"slices"
	"testing"
)

// Loopback sockets avoid requiring the host to have the simulated interfaces.
func tcpTestAuthority(capacity int, bind func(netip.Addr) error) *Authority {
	return New(Config{
		TCPCapacity: capacity,
		ListenPacket: func(_, address string) (net.PacketConn, error) {
			ip := netip.MustParseAddrPort(address).Addr()
			conn, err := net.ListenPacket("udp4", "127.0.0.1:0")
			if err != nil {
				return nil, err
			}
			port := conn.LocalAddr().(*net.UDPAddr).AddrPort().Port()
			return testAddressedPacket{conn, net.UDPAddrFromAddrPort(netip.AddrPortFrom(ip, port))}, nil
		},
		ListenTCP: func(_, address string) (net.Listener, error) {
			ip := netip.MustParseAddrPort(address).Addr()
			if err := bind(ip); err != nil {
				return nil, err
			}
			listener, err := net.Listen("tcp4", "127.0.0.1:0")
			if err != nil {
				return nil, err
			}
			port := listener.Addr().(*net.TCPAddr).AddrPort().Port()
			return testAddressedListener{listener, net.TCPAddrFromAddrPort(netip.AddrPortFrom(ip, port))}, nil
		},
	})
}

func TestTCPRetryBindsOnlyMissingListenersInRequestOrder(t *testing.T) {
	vpn := netip.MustParseAddr("192.0.2.1")
	wifi := netip.MustParseAddr("192.0.2.2")
	wired := netip.MustParseAddr("192.0.2.3")
	lan := netip.MustParseAddr("192.0.2.4")
	plan := AddressPlan{Primary: []netip.Addr{vpn, wifi, wired}, HostOnly: lan}
	denied := map[netip.Addr]bool{vpn: true, wired: true, lan: true}
	var attempts []netip.Addr
	a := tcpTestAuthority(4, func(ip netip.Addr) error {
		attempts = append(attempts, ip)
		if denied[ip] {
			return errors.New("temporarily unavailable")
		}
		return nil
	})
	defer a.Close()
	lease, err := a.AcquirePlan([16]byte{1}, 1, [16]byte{2}, plan)
	if err != nil {
		t.Fatal(err)
	}
	prepare := func(want ...netip.Addr) []netip.AddrPort {
		t.Helper()
		attempts = nil
		if err := lease.PrepareTCP(); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(attempts, want) {
			t.Fatalf("attempted %v, want %v", attempts, want)
		}
		endpoints := lease.TCPEndpoints()
		if a.tcpCount != len(endpoints) {
			t.Fatalf("charged %d for %v", a.tcpCount, endpoints)
		}
		return endpoints
	}
	first := prepare(vpn, wifi, wired, lan)
	if len(first) != 1 || first[0].Addr() != wifi {
		t.Fatalf("lost the working listener: %v", first)
	}
	_, release, err := lease.Claim()
	if err != nil {
		t.Fatal(err)
	}
	frozen := lease.TCP()
	delete(denied, wired)
	delete(denied, lan)
	if err := lease.PrepareTCP(); !errors.Is(err, ErrActive) {
		t.Fatal("prepared listeners during active ICE", err)
	}
	release()
	second := prepare(vpn, wired, lan)
	if len(second) != 3 || second[0] != first[0] || second[1].Addr() != wired || second[2].Addr() != lan {
		t.Fatalf("partial retry: %v", second)
	}
	delete(denied, vpn)
	last := prepare(vpn)
	_, primary := lease.PrimaryEndpoints()
	if len(last) != 4 || last[0].Addr() != vpn || !slices.Equal(last[1:], second) || !slices.Equal(primary, last[:3]) {
		t.Fatalf("listener identity or LAN isolation lost: %v, primary %v", last, primary)
	}
	if !slices.Equal(prepare(), last) || len(frozen.endpoints) != 1 || frozen.endpoints[0].address != first[0] {
		t.Fatal("retry changed a published TCP mux")
	}
	if err := lease.Close(); err != nil || a.tcpCount != 0 || a.udpCount != 0 {
		t.Fatalf("close: %v, UDP=%d TCP=%d", err, a.udpCount, a.tcpCount)
	}
}

func TestTCPStandbyLeavesRoomForFailedPrimary(t *testing.T) {
	primary := netip.MustParseAddr("192.0.2.1")
	lan := netip.MustParseAddr("192.0.2.2")
	wifi := netip.MustParseAddr("192.0.2.3")
	unavailable := true
	a := tcpTestAuthority(2, func(ip netip.Addr) error {
		if ip == lan {
			t.Fatal("a spare would block the primary's next attempt")
		}
		if ip == primary && unavailable {
			return errors.New("temporarily unavailable")
		}
		return nil
	})
	defer a.Close()
	plan := AddressPlan{Primary: []netip.Addr{primary, wifi}, HostOnly: lan}
	lease, err := a.AcquirePlan([16]byte{1}, 1, [16]byte{2}, plan)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()
	if err := lease.PrepareTCP(); err != nil || len(lease.TCPEndpoints()) != 1 {
		t.Fatal("lost surviving primary", err)
	}
	unavailable = false
	if err := lease.PrepareTCP(); err != nil || len(lease.TCPEndpoints()) != 2 {
		t.Fatal("failed to recover primary", err)
	}
}

func TestOptionalTCPRetryPreservesEssentialOpportunity(t *testing.T) {
	ips := []netip.Addr{netip.MustParseAddr("127.0.0.1"), netip.MustParseAddr("127.0.0.2")}
	unavailable := true
	a := tcpTestAuthority(4, func(ip netip.Addr) error {
		if unavailable && ip == ips[1] {
			return errors.New("temporarily unavailable")
		}
		return nil
	})
	defer a.Close()
	req, err := a.Request([16]byte{1}, 1, [16]byte{1}, AddressPlan{Primary: ips})
	if err != nil {
		t.Fatal(err)
	}
	res, err := req.ReserveOptional()
	if err != nil {
		t.Fatal(err)
	}
	opt, err := res.Activate(netip.Addr{})
	if err != nil {
		t.Fatal(err)
	}
	defer opt.Close()
	if err := opt.PrepareTCP(); err != nil {
		t.Fatal(err)
	}
	unavailable = false
	other, err := a.Acquire([16]byte{2}, 1, [16]byte{2}, ips[:1])
	if err != nil {
		t.Fatal(err)
	}
	if err := other.PrepareTCP(); err != nil {
		t.Fatal(err)
	}
	if err := opt.PrepareTCP(); err != nil || len(opt.TCPEndpoints()) != 1 {
		t.Fatal("optional retry spent the essential reserve", err)
	}
	if err := other.Close(); err != nil {
		t.Fatal(err)
	}
	if err := opt.PrepareTCP(); err != nil || len(opt.TCPEndpoints()) != 2 {
		t.Fatal("optional retry missed newly available capacity", err)
	}
}

func TestAllTCPBindsFailWithoutDisturbingUDP(t *testing.T) {
	first, second := errors.New("first refused"), errors.New("second refused")
	ips := []netip.Addr{netip.MustParseAddr("127.0.0.1"), netip.MustParseAddr("127.0.0.2")}
	a := tcpTestAuthority(2, func(ip netip.Addr) error {
		if ip == ips[0] {
			return first
		}
		return second
	})
	defer a.Close()
	lease, err := a.Acquire([16]byte{1}, 1, [16]byte{2}, ips)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()
	before := lease.Endpoints()
	if err := lease.PrepareTCP(); !errors.Is(err, first) || !errors.Is(err, second) {
		t.Fatalf("missing failure causes: %v", err)
	}
	mux, release, err := lease.Claim()
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if len(mux.GetListenAddresses()) != len(ips) || !slices.Equal(lease.Endpoints(), before) || lease.TCP() != nil || a.tcpCount != 0 {
		t.Fatal("TCP failure changed UDP or published an empty TCP mux")
	}
}

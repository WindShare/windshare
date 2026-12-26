package socketauthority

import (
	"errors"
	"net"
	"net/netip"
	"testing"
)

func TestPartialUDPBindPreservesPlanAndCapacity(t *testing.T) {
	lan := netip.MustParseAddr("127.0.0.1")
	tunnel := netip.MustParseAddr("2001:db8::2")
	plan := AddressPlan{Primary: []netip.Addr{tunnel, lan}}
	var calls int
	a := New(Config{
		UDPCapacity: 4, TCPCapacity: 4,
		ListenPacket: func(network, address string) (net.PacketConn, error) {
			calls++
			if network == "udp6" {
				return nil, errors.New("tunnel address disappeared")
			}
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
	if !lease.SameAllocation(same) || calls != 2 {
		t.Fatalf("partial lease replaced, binds=%d", calls)
	}
	direct, err := a.AcquirePlan(session, 1, path, plan)
	if err != nil {
		t.Fatal(err)
	}
	defer direct.Close()
	if !direct.SameAllocation(lease) {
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
	if calls != 3 || extra.HostOnly().IsValid() {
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

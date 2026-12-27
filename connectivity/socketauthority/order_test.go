package socketauthority

import (
	"net"
	"net/netip"
	"slices"
	"testing"
)

// Fake addresses expose ordering without relying on configured host interfaces.
type orderedPacket struct {
	net.PacketConn
	address net.Addr
}

func (p orderedPacket) LocalAddr() net.Addr { return p.address }

func TestSocketEndpointsPreserveFrozenInterfaceOpportunityOrder(t *testing.T) {
	addresses := []netip.Addr{netip.MustParseAddr("10.0.0.1"), netip.MustParseAddr("2001:db8::1"), netip.MustParseAddr("192.168.1.1"), netip.MustParseAddr("10.0.0.2")}
	authority := New(Config{ListenPacket: func(_, address string) (net.PacketConn, error) {
		connection, err := net.ListenPacket("udp4", "127.0.0.1:0")
		if err != nil {
			return nil, err
		}
		local, err := net.ResolveUDPAddr("udp", address)
		if err != nil {
			_ = connection.Close()
			return nil, err
		}
		local.Port = connection.LocalAddr().(*net.UDPAddr).Port
		return orderedPacket{connection, local}, nil
	}})
	defer authority.Close()
	lease, err := authority.Acquire([16]byte{1}, 1, [16]byte{1}, append(slices.Clone(addresses), addresses[0]))
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()
	got := lease.Endpoints()
	if len(got) != len(addresses) {
		t.Fatal(got)
	}
	for i, endpoint := range got {
		if endpoint.Addr().Unmap() != addresses[i] {
			t.Fatalf("priority order=%v, want %v", got, addresses)
		}
	}
	updated := []netip.Addr{addresses[2], addresses[0], addresses[1], addresses[3]}
	retry, err := authority.Acquire([16]byte{1}, 1, [16]byte{1}, updated)
	if err != nil {
		t.Fatal(err)
	}
	defer retry.Close()
	if !retry.SameAllocation(lease) || !slices.Equal(retry.Endpoints(), got) {
		t.Fatal("reordered request changed the warm ports or their published order")
	}
	updated[0] = netip.MustParseAddr("192.168.1.2")
	if _, err := authority.Acquire([16]byte{1}, 1, [16]byte{1}, updated); err != ErrInvalid {
		t.Fatalf("changed mandatory address accepted: %v", err)
	}
}

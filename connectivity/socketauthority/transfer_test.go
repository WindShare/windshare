package socketauthority

import (
	"errors"
	"net"
	"net/netip"
	"testing"
)

func TestUDPTransferCombinesFreeAndClosingSlotsExactlyOnce(t *testing.T) {
	for _, finish := range []string{"activate", "cancel between releases", "bind failure", "retire"} {
		t.Run(finish, func(t *testing.T) {
			fail := false
			a := New(Config{UDPCapacity: 3, ListenPacket: func(_, address string) (net.PacketConn, error) {
				if fail {
					return nil, net.ErrClosed
				}
				return listenAddressedUDP(netip.MustParseAddrPort(address).Addr())
			}})
			defer a.Close()
			var donors []*Lease
			for _, id := range []byte{1, 2} {
				res, err := socketRequest(t, a, id).ReserveOptional()
				if err != nil {
					t.Fatal(err)
				}
				donor, err := res.Activate(netip.Addr{})
				if err != nil {
					t.Fatal(err)
				}
				donors = append(donors, donor)
			}
			plan := AddressPlan{Primary: []netip.Addr{
				netip.MustParseAddr("192.0.2.1"), netip.MustParseAddr("192.0.2.2"), netip.MustParseAddr("192.0.2.3"),
			}}
			req, err := a.Request([16]byte{3}, 1, [16]byte{1}, plan)
			if err != nil {
				t.Fatal(err)
			}
			observed := req.Changes()
			if req.Shortage(observed) != 2 || req.ReserveFrom(observed, donors[:1]) != nil ||
				req.ReserveFrom(observed, []*Lease{donors[0], donors[0]}) != nil || a.udpReserved != 0 {
				t.Fatal("incomplete or duplicate donors committed a partial transfer")
			}
			next := req.ReserveFrom(observed, donors)
			if next == nil || a.udpReserved != 1 || a.udpCount != 2 {
				t.Fatal("expected one free slot reserved and two still physically occupied")
			}
			defer next.Close()
			if err := donors[1].Close(); err != nil {
				t.Fatal(err)
			}
			if !errors.Is(next.Ready(), ErrCapacity) || a.udpReserved != 2 || a.udpCount != 1 {
				t.Fatal("transfer became usable before the final close")
			}
			if _, err := socketRequest(t, a, 4).Reserve(); !errors.Is(err, ErrCapacity) {
				t.Fatal("a competing request could consume the partial release")
			}
			switch finish {
			case "cancel between releases":
				next.Close()
				if a.udpReserved != 0 {
					t.Fatal("cancel retained the initial or transferred slot")
				}
			case "retire":
				a.Retire(1)
				if !errors.Is(next.Ready(), ErrRetired) {
					t.Fatal("retirement did not interrupt the pending transfer")
				}
				next.Close()
			}
			if err := donors[0].Close(); err != nil {
				t.Fatal(err)
			}
			if finish == "activate" || finish == "bind failure" {
				if err := next.Ready(); err != nil || a.udpReserved != 3 || a.udpCount != 0 {
					t.Fatal("incomplete transfer after physical release", err)
				}
				fail = finish == "bind failure"
				lease, err := next.Activate(netip.Addr{})
				if fail && !errors.Is(err, net.ErrClosed) || !fail && (err != nil || len(lease.Endpoints()) != 3) {
					t.Fatal("unexpected activation result", err)
				}
				if err := lease.Close(); err != nil {
					t.Fatal(err)
				}
			}
			next.Close()
			if a.udpReserved != 0 || a.udpCount != 0 || len(a.reservations) != 0 {
				t.Fatal("late releases or repeated close corrupted capacity accounting")
			}
		})
	}
}

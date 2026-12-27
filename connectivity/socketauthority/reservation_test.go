package socketauthority

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"testing"
)

func socketRequest(t *testing.T, a *Authority, path byte) *Request {
	t.Helper()
	r, err := a.Request([16]byte{1}, 1, [16]byte{path}, AddressPlan{Primary: []netip.Addr{netip.MustParseAddr("127.0.0.1")}})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestOptionalTCPPoolIsIsolatedFromMandatoryUDP(t *testing.T) {
	allocations := 0
	a := New(Config{UDPCapacity: 2, TCPCapacity: 1, ListenPacket: func(network, address string) (net.PacketConn, error) {
		allocations++
		return net.ListenPacket(network, address)
	}})
	defer a.Close()
	first, err := socketRequest(t, a, 1).Reserve()
	if err != nil {
		t.Fatal(err)
	}
	second, err := socketRequest(t, a, 2).Reserve()
	if err != nil {
		t.Fatal(err)
	}
	if allocations != 0 {
		t.Fatal("reservation opened sockets")
	}
	waiting := socketRequest(t, a, 3)
	changed := waiting.Changes()
	_, err = waiting.Reserve()
	capacity, ok := errors.AsType[*CapacityError](err)
	if !ok || capacity.Protocol != "udp" || capacity.Used != 0 || capacity.Reserved != 2 || capacity.Requested != 1 || capacity.Limit != 2 {
		t.Fatal("missing exact UDP capacity cause", err)
	}
	if capacity.Error() == "" || !errors.Is(err, ErrCapacity) {
		t.Fatal(err)
	}
	lease, err := first.Activate(netip.Addr{})
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()
	// Optional TCP has an independent ledger, so reserving all remaining UDP
	// slots does not block TCP preparation and TCP never reduces UDP headroom.
	if err := lease.PrepareTCP(); err != nil {
		t.Fatal("TCP blocked by unrelated UDP reservation", err)
	}
	second.Close()
	second.Close()
	select {
	case <-changed:
	default:
		t.Fatal("no release notification")
	}
	third, err := waiting.Reserve()
	if err != nil {
		t.Fatal("TCP listener starved mandatory UDP reservation", err)
	}
	thirdLease, err := third.Activate(netip.Addr{})
	if err != nil {
		t.Fatal(err)
	}
	defer thirdLease.Close()
	err = thirdLease.PrepareTCP()
	tcpCap, ok := errors.AsType[*CapacityError](err)
	if !ok || !errors.Is(err, ErrCapacity) || tcpCap.Protocol != "tcp" || tcpCap.Used != 1 || tcpCap.Requested != 1 || tcpCap.Limit != 1 {
		t.Fatalf("expected isolated TCP capacity error, got %v", err)
	}
	if _, err := first.Activate(netip.Addr{}); !errors.Is(err, ErrInvalid) {
		t.Fatal("reservation activated twice", err)
	}
	first.Close()
}

type testAddressedListener struct {
	net.Listener
	address *net.TCPAddr
}

func (l testAddressedListener) Addr() net.Addr { return l.address }

type testAddressedPacket struct {
	net.PacketConn
	address *net.UDPAddr
}

func (p testAddressedPacket) LocalAddr() net.Addr { return p.address }

// The host need not own the test addresses. Real loopback sockets preserve
// port identity and exercise the mux lifetime without external traffic.
func listenAddressedUDP(ip netip.Addr) (net.PacketConn, error) {
	conn, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	port := conn.LocalAddr().(*net.UDPAddr).AddrPort().Port()
	return testAddressedPacket{conn, net.UDPAddrFromAddrPort(netip.AddrPortFrom(ip, port))}, nil
}

func listenAddressedTCP(ip netip.Addr) (net.Listener, error) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	port := listener.Addr().(*net.TCPAddr).AddrPort().Port()
	return testAddressedListener{listener, net.TCPAddrFromAddrPort(netip.AddrPortFrom(ip, port))}, nil
}

func TestMultiHomedOptionalPathsAndEssentialReserveFitDefaultBudgets(t *testing.T) {
	for _, addressCount := range []int{11, MaxAddressesPerPath} {
		t.Run(fmt.Sprintf("%d-addresses", addressCount), func(t *testing.T) {
			var transientFailure netip.Addr
			a := tcpTestAuthority(DefaultTCPCapacity, func(ip netip.Addr) error {
				if ip == transientFailure {
					transientFailure = netip.Addr{}
					return errors.New("listener temporarily unavailable")
				}
				return nil
			})
			defer a.Close()
			addresses := make([]netip.Addr, 0, addressCount)
			for i := 1; i <= addressCount; i++ {
				addresses = append(addresses, netip.AddrFrom4([4]byte{192, 0, 2, byte(i)}))
			}
			openPath := func(path byte, optional bool) *Lease {
				t.Helper()
				req, err := a.Request([16]byte{1}, 1, [16]byte{path}, AddressPlan{Primary: addresses})
				if err != nil {
					t.Fatal(err)
				}
				var res *Reservation
				if optional {
					res, err = req.ReserveOptional()
				} else {
					res, err = req.Reserve()
				}
				if err != nil {
					t.Fatalf("path %d (optional=%v) reserve failed: %v", path, optional, err)
				}
				lease, err := res.Activate(netip.Addr{})
				if err != nil {
					t.Fatalf("path %d activate failed: %v", path, err)
				}
				t.Cleanup(func() { _ = lease.Close() })
				retrying := transientFailure.IsValid()
				if err := lease.PrepareTCP(); err != nil {
					t.Fatalf("path %d PrepareTCP failed: %v", path, err)
				}
				initial := lease.TCPEndpoints()
				if retrying && len(initial) != addressCount-1 {
					t.Fatalf("expected only one missing listener, got %v", initial)
				}
				if err := lease.PrepareTCP(); err != nil {
					t.Fatalf("path %d retry failed: %v", path, err)
				}
				got := lease.TCPEndpoints()
				if len(got) != addressCount || !slices.Equal(got[:len(initial)], initial) {
					t.Fatalf("path %d expected %d stable TCP listeners, before=%v after=%v", path, addressCount, initial, got)
				}
				return lease
			}
			// Three direct paths (1 essential + 2 optional throughput exploration)
			// plus a fourth incoming essential path must all fit default budgets.
			openPath(1, false)
			openPath(2, true)
			openPath(3, true)
			if addressCount == MaxAddressesPerPath {
				req, err := a.Request([16]byte{1}, 1, [16]byte{4}, AddressPlan{Primary: addresses})
				if err != nil {
					t.Fatal(err)
				}
				if _, err := req.ReserveOptional(); !errors.Is(err, ErrCapacity) {
					t.Fatalf("optional path consumed last essential slot: %v", err)
				}
				// The fourth path owns the essential opportunity even if it
				// needs a second attempt to open its last listener.
				transientFailure = addresses[len(addresses)-1]
			}
			openPath(4, false)
		})
	}
}

func TestOptionalTCPRespectsEssentialTCPReserve(t *testing.T) {
	a := New(Config{UDPCapacity: 3, TCPCapacity: 2})
	defer a.Close()
	firstRes, err := socketRequest(t, a, 1).Reserve()
	if err != nil {
		t.Fatal(err)
	}
	first, err := firstRes.Activate(netip.Addr{})
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	if err := first.PrepareTCP(); err != nil {
		t.Fatal(err)
	}
	optRes, err := socketRequest(t, a, 2).ReserveOptional()
	if err != nil {
		t.Fatal(err)
	}
	opt, err := optRes.Activate(netip.Addr{})
	if err != nil {
		t.Fatal(err)
	}
	defer opt.Close()
	if err := opt.PrepareTCP(); !errors.Is(err, ErrCapacity) {
		t.Fatalf("optional TCP consumed reserved essential TCP slot: %v", err)
	}
	essentialRes, err := socketRequest(t, a, 3).Reserve()
	if err != nil {
		t.Fatal(err)
	}
	essential, err := essentialRes.Activate(netip.Addr{})
	if err != nil {
		t.Fatal(err)
	}
	defer essential.Close()
	if err := essential.PrepareTCP(); err != nil {
		t.Fatalf("essential path could not claim reserved TCP slot: %v", err)
	}
}

func TestReservationRetainsExistingPathAndRejectsRetirement(t *testing.T) {
	for _, retirement := range []string{"none", "generation", "authority"} {
		t.Run(retirement, func(t *testing.T) {
			a := New(Config{UDPCapacity: 1})
			defer a.Close()
			r := socketRequest(t, a, 1)
			initial, _ := r.Reserve()
			lease, err := initial.Activate(netip.Addr{})
			if err != nil {
				t.Fatal(err)
			}
			retained, err := r.Reserve()
			if err != nil {
				t.Fatal("existing path charged twice", err)
			}
			if err := lease.Close(); err != nil {
				t.Fatal(err)
			}
			switch retirement {
			case "generation":
				a.Retire(1)
			case "authority":
				_ = a.Close()
			}
			reused, err := retained.Activate(netip.Addr{})
			if retirement == "none" {
				if err != nil {
					t.Fatal(err)
				}
				_ = reused.Close()
			} else if err == nil {
				t.Fatal("retired allocation revived")
			}
			retained.Close()
		})
	}
}

func TestReservationAbandonmentAndFailedActivationReturnCapacity(t *testing.T) {
	a := New(Config{UDPCapacity: 1, ListenPacket: func(string, string) (net.PacketConn, error) {
		return nil, errors.New("bind failed")
	}})
	defer a.Close()
	r := socketRequest(t, a, 1)
	first, _ := r.Reserve()
	if _, err := r.Reserve(); !errors.Is(err, ErrCapacity) {
		t.Fatal("same path reserved twice", err)
	}
	first.Close()
	second, err := r.Reserve()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := second.Activate(netip.Addr{}); err == nil {
		t.Fatal("bind failure lost")
	}
	third, err := r.Reserve()
	if err != nil {
		t.Fatal("failed bind leaked capacity", err)
	}
	a.Retire(1)
	if _, err := third.Activate(netip.Addr{}); !errors.Is(err, ErrRetired) {
		t.Fatal(err)
	}
	if _, err := r.Reserve(); !errors.Is(err, ErrRetired) {
		t.Fatal(err)
	}
	_ = a.Close()
	if _, err := r.Reserve(); !errors.Is(err, ErrClosed) {
		t.Fatal(err)
	}
	var absent *Reservation
	absent.Close()
	if _, err := a.Request([16]byte{1}, 1, [16]byte{1}, AddressPlan{Primary: []netip.Addr{netip.MustParseAddr("127.0.0.1"), netip.MustParseAddr("127.0.0.2")}}); !errors.Is(err, ErrInvalid) {
		t.Fatal("impossible request should not queue", err)
	}
}

func TestActivationCannotChangeRequiredAddressOrSpendInvalidReservation(t *testing.T) {
	ip := netip.MustParseAddr("127.0.0.1")
	other := netip.MustParseAddr("127.0.0.2")
	primary := AddressPlan{Primary: []netip.Addr{ip}}
	lan := AddressPlan{HostOnly: ip}
	a := New(Config{UDPCapacity: 1})
	defer a.Close()
	for _, tc := range []struct {
		plan, current AddressPlan
	}{
		{lan, AddressPlan{HostOnly: other}},
		{lan, AddressPlan{}},
		{lan, primary},
		{primary, lan},
		{primary, AddressPlan{Primary: []netip.Addr{ip}, HostOnly: netip.IPv6Unspecified()}},
		{primary, AddressPlan{Primary: []netip.Addr{other}}},
		{primary, AddressPlan{Primary: []netip.Addr{other, ip}}},
	} {
		req, err := a.Request([16]byte{1}, 1, [16]byte{1}, tc.plan)
		if err != nil {
			t.Fatal(err)
		}
		res, err := req.Reserve()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := res.ActivatePlan(tc.current, OrdinaryRecovery); !errors.Is(err, ErrInvalid) || a.udpReserved != 0 || a.udpCount != 0 {
			t.Fatalf("invalid activation: err=%v reserved=%d used=%d", err, a.udpReserved, a.udpCount)
		}
	}
}

func TestActiveLeaseReplacementAllocatesIsolatedSocketsAndPreservesUnclaimedReuse(t *testing.T) {
	a := New(Config{UDPCapacity: 2, TCPCapacity: 2})
	defer a.Close()
	r := socketRequest(t, a, 1)

	res1, err := r.Reserve()
	if err != nil {
		t.Fatal(err)
	}
	lease1, err := res1.Activate(netip.Addr{})
	if err != nil {
		t.Fatal(err)
	}
	if err := lease1.PrepareTCP(); err != nil {
		t.Fatal(err)
	}
	_, release1, err := lease1.Claim()
	if err != nil {
		t.Fatal(err)
	}

	// While lease1 holds exclusive ICE ownership, a replacement on the same
	// (session, generation, path) must allocate isolated sockets rather than
	// colliding on lease1's mux.
	res2, err := r.Reserve()
	if err != nil {
		t.Fatalf("reserve replacement while active: %v", err)
	}
	lease2, err := res2.Activate(netip.Addr{})
	if err != nil {
		t.Fatalf("activate replacement while active: %v", err)
	}
	if lease1.SameAllocation(lease2) {
		t.Fatal("replacement reused active allocation")
	}
	if lease1.Endpoints()[0] == lease2.Endpoints()[0] {
		t.Fatal("replacement shared physical UDP endpoint with active owner")
	}
	// Original allocation still enforces exclusive ICE ownership.
	if _, _, err := lease1.Claim(); !errors.Is(err, ErrActive) {
		t.Fatalf("superseded active lease lost Claim guard: %v", err)
	}
	if err := lease2.PrepareTCP(); err != nil {
		t.Fatalf("replacement PrepareTCP: %v", err)
	}
	_, release2, err := lease2.Claim()
	if err != nil {
		t.Fatalf("replacement Claim: %v", err)
	}

	// Closing the superseded allocation must release only its own ledger share
	// without evicting lease2 from the path's reusable slot.
	release1()
	if err := lease1.Close(); err != nil {
		t.Fatal(err)
	}
	if a.udpCount != 1 || a.tcpCount != 1 || len(a.entries) != 1 || a.paths[r.key] != lease2.entry {
		t.Fatalf("closing superseded lease corrupted state: udp=%d tcp=%d entries=%d current=%v",
			a.udpCount, a.tcpCount, len(a.entries), a.paths[r.key] == lease2.entry)
	}

	// Once lease2 releases its ICE claim, serialized retries must reuse lease2's
	// warm local endpoints (preserving UPnP/PCP/NAT-PMP port mappings).
	release2()
	res3, err := r.Reserve()
	if err != nil {
		t.Fatalf("reserve serialized retry: %v", err)
	}
	lease3, err := res3.Activate(netip.Addr{})
	if err != nil {
		t.Fatalf("activate serialized retry: %v", err)
	}
	if !lease2.SameAllocation(lease3) || lease2.Endpoints()[0] != lease3.Endpoints()[0] {
		t.Fatal("serialized retry failed to reuse unclaimed allocation")
	}
	if err := lease3.Close(); err != nil {
		t.Fatal(err)
	}
	if err := lease2.Close(); err != nil {
		t.Fatal(err)
	}
	if a.udpCount != 0 || a.tcpCount != 0 || len(a.entries) != 0 || len(a.paths) != 0 {
		t.Fatalf("leaked socket accounting: udp=%d tcp=%d entries=%d paths=%d",
			a.udpCount, a.tcpCount, len(a.entries), len(a.paths))
	}
}

func TestClaimReleaseNotifiesTightCapacityWaiterAndAuthorityCloseCleansSuperseded(t *testing.T) {
	t.Run("claim release wakes tight capacity reuse", func(t *testing.T) {
		a := New(Config{UDPCapacity: 1})
		defer a.Close()
		r := socketRequest(t, a, 1)
		res1, err := r.Reserve()
		if err != nil {
			t.Fatal(err)
		}
		lease1, err := res1.Activate(netip.Addr{})
		if err != nil {
			t.Fatal(err)
		}
		defer lease1.Close()
		_, release1, err := lease1.Claim()
		if err != nil {
			t.Fatal(err)
		}
		changed := r.Changes()
		if _, err := r.Reserve(); !errors.Is(err, ErrCapacity) {
			t.Fatalf("tight capacity replacement err = %v, want ErrCapacity", err)
		}
		// Releasing ICE ownership without closing lease1 must wake waiters so
		// the queued retry can immediately reuse the now-unclaimed allocation.
		release1()
		select {
		case <-changed:
		default:
			t.Fatal("Claim release did not notify capacity waiters")
		}
		res2, err := r.Reserve()
		if err != nil {
			t.Fatalf("reserve after Claim release: %v", err)
		}
		lease2, err := res2.Activate(netip.Addr{})
		if err != nil {
			t.Fatal(err)
		}
		if !lease1.SameAllocation(lease2) {
			t.Fatal("retry after Claim release did not reuse warm allocation")
		}
		_ = lease2.Close()
	})

	t.Run("authority close closes both superseded and current allocations", func(t *testing.T) {
		a := New(Config{UDPCapacity: 2})
		r := socketRequest(t, a, 1)
		lease1, err := a.Acquire([16]byte{1}, 1, [16]byte{1}, r.plan.Primary)
		if err != nil {
			t.Fatal(err)
		}
		_, release1, err := lease1.Claim()
		if err != nil {
			t.Fatal(err)
		}
		defer release1()
		lease2, err := a.Acquire([16]byte{1}, 1, [16]byte{1}, r.plan.Primary)
		if err != nil {
			t.Fatal(err)
		}
		if lease1.SameAllocation(lease2) {
			t.Fatal("Acquire did not allocate replacement while active")
		}
		if err := a.Close(); err != nil {
			t.Fatal(err)
		}
		if a.udpCount != 0 || len(a.entries) != 0 || len(a.paths) != 0 {
			t.Fatalf("Authority.Close left open resources: udp=%d entries=%d paths=%d",
				a.udpCount, len(a.entries), len(a.paths))
		}
		_ = lease1.Close()
		_ = lease2.Close()
	})
}

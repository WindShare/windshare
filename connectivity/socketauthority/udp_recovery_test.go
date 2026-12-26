package socketauthority

import (
	"errors"
	"net"
	"net/netip"
	"slices"
	"testing"
)

func recoveryAuthority(t *testing.T, capacity int, unavailable *netip.Addr) *Authority {
	t.Helper()
	a := New(Config{UDPCapacity: capacity, ListenPacket: func(_, address string) (net.PacketConn, error) {
		ip := netip.MustParseAddrPort(address).Addr()
		if ip == *unavailable {
			return nil, errors.New("transient UDP bind failure")
		}
		return listenAddressedUDP(ip)
	}})
	t.Cleanup(func() { _ = a.Close() })
	return a
}

func TestOrdinaryUDPRetryCanFinishFourthPathWithinDefaultBudget(t *testing.T) {
	var unavailable netip.Addr
	a := recoveryAuthority(t, 0, &unavailable)
	var plan AddressPlan
	for i := range MaxAddressesPerPath {
		plan.Primary = append(plan.Primary, netip.AddrFrom4([4]byte{192, 0, 2, byte(i + 1)}))
	}
	open := func(session, path byte, optional bool) *Lease {
		t.Helper()
		req, err := a.Request([16]byte{session}, 1, [16]byte{path}, plan)
		if err != nil {
			t.Fatal(err)
		}
		reserve := req.Reserve
		if optional {
			reserve = req.ReserveOptional
		}
		res, err := reserve()
		if err != nil {
			t.Fatal(err)
		}
		l, err := res.Activate(plan.HostOnly)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = l.Close() })
		return l
	}
	open(1, 1, false)
	open(1, 2, true)
	open(1, 3, true)
	unavailable = plan.Primary[0]
	ordinary := open(2, 1, false)
	before := ordinary.Endpoints()
	if a.udpCount != DefaultUDPCapacity-1 {
		t.Fatalf("unexpected UDP usage %d", a.udpCount)
	}
	unavailable = netip.Addr{}
	retry := open(2, 1, false)
	if !retry.SameAllocation(ordinary) || !slices.Equal(retry.PrimaryAddresses(), plan.Primary) ||
		!slices.Equal(retry.Endpoints()[1:], before) || a.udpCount != DefaultUDPCapacity || a.udpReserved != 0 {
		t.Fatalf("retry endpoints=%v used=%d reserved=%d", retry.Endpoints(), a.udpCount, a.udpReserved)
	}
}

func TestUDPRetryProtectsEssentialCapacityFromExploration(t *testing.T) {
	first := netip.MustParseAddr("192.0.2.1")
	second := netip.MustParseAddr("192.0.2.2")
	unavailable := second
	a := recoveryAuthority(t, 4, &unavailable)
	req, err := a.Request([16]byte{1}, 1, [16]byte{2}, AddressPlan{Primary: []netip.Addr{first, second}})
	if err != nil {
		t.Fatal(err)
	}
	res, err := req.ReserveOptional()
	if err != nil {
		t.Fatal(err)
	}
	optional, err := res.Activate(netip.Addr{})
	if err != nil {
		t.Fatal(err)
	}
	defer optional.Close()
	unavailable = netip.Addr{}
	other, err := a.Acquire([16]byte{2}, 1, [16]byte{1}, []netip.Addr{first})
	if err != nil {
		t.Fatal(err)
	}
	retry := func(want int) {
		t.Helper()
		l, err := a.Acquire([16]byte{1}, 1, [16]byte{2}, []netip.Addr{first, second})
		if err != nil {
			t.Fatal(err)
		}
		defer l.Close()
		if !l.SameAllocation(optional) || len(l.Endpoints()) != want {
			t.Fatalf("optional endpoints=%v, want %d", l.Endpoints(), want)
		}
	}
	retry(1)
	_ = other.Close()
	retry(2)
}

func TestUDPStandbyRecoversOnlyAfterPrimaryAndReservationFit(t *testing.T) {
	first := netip.MustParseAddr("192.0.2.1")
	second := netip.MustParseAddr("192.0.2.2")
	standby := netip.MustParseAddr("2001:db8::1")
	unavailable := first
	a := recoveryAuthority(t, 3, &unavailable)
	held, err := socketRequest(t, a, 2).Reserve()
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	plan := AddressPlan{Primary: []netip.Addr{first, second}, HostOnly: standby}
	acquire := func() *Lease {
		t.Helper()
		l, err := a.AcquirePlan([16]byte{1}, 1, [16]byte{1}, plan)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = l.Close() })
		return l
	}
	warm := acquire().Endpoints()
	if len(warm) != 1 || warm[0].Addr() != second || acquire().HostOnly().IsValid() {
		t.Fatal("standby spent the missing primary's slot")
	}
	unavailable = netip.Addr{}
	retry := acquire()
	if !slices.Equal(retry.PrimaryAddresses(), plan.Primary) || !slices.Equal(retry.Endpoints()[1:], warm) {
		t.Fatalf("recovered endpoints=%v, original=%v", retry.Endpoints(), warm)
	}
	primaries := retry.Endpoints()
	if acquire().HostOnly().IsValid() || a.udpReserved != 1 {
		t.Fatal("standby spent an outstanding reservation")
	}
	held.Close()
	recovered := acquire()
	udp, _ := recovered.PrimaryEndpoints()
	if !recovered.SameAllocation(retry) || recovered.HostOnly() != standby ||
		!slices.Equal(udp, primaries) || a.udpCount != 3 || a.udpReserved != 0 {
		t.Fatalf("standby recovery changed primary ports or capacity: %v", recovered.Endpoints())
	}
}

func TestStandbyUsesOnlyCapacityThatCannotBlockAnotherSession(t *testing.T) {
	first := netip.MustParseAddr("192.0.2.1")
	second := netip.MustParseAddr("192.0.2.2")
	standby := netip.MustParseAddr("2001:db8::1")
	plan := AddressPlan{Primary: []netip.Addr{first, second}, HostOnly: standby}
	for _, tc := range []struct {
		name        string
		capacity    int
		session     byte
		generation  uint64
		unavailable netip.Addr
		wantStandby bool
	}{
		// After a one-slot reservation and two primary binds the next
		// receiver needs two of the remaining slots.
		{"already short", 4, 2, 1, netip.Addr{}, true},
		{"exact fit", 5, 2, 1, netip.Addr{}, false},
		{"one extra slot", 6, 2, 1, netip.Addr{}, true},
		{"same receiver", 5, 1, 1, netip.Addr{}, true},
		{"retired generation", 5, 2, 2, netip.Addr{}, true},
		{"exact fit after partial bind", 4, 2, 1, second, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := recoveryAuthority(t, tc.capacity, &tc.unavailable)
			held, err := socketRequest(t, a, 1).Reserve()
			if err != nil {
				t.Fatal(err)
			}
			defer held.Close()
			if tc.generation > 1 {
				a.Retire(1)
			}
			acquire := func() *Lease {
				t.Helper()
				l, err := a.AcquirePlan([16]byte{tc.session}, tc.generation, [16]byte{2}, plan)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = l.Close() })
				return l
			}
			lease := acquire()
			if lease.HostOnly().IsValid() != tc.wantStandby {
				t.Fatalf("standby=%v, want bound=%v", lease.HostOnly(), tc.wantStandby)
			}
			before, _ := lease.PrimaryEndpoints()
			held.Close()
			retry := acquire()
			after, _ := retry.PrimaryEndpoints()
			if !retry.SameAllocation(lease) || retry.HostOnly() != standby || !slices.Equal(before, after) {
				t.Fatalf("retry lost warm ports or standby: %v -> %v", before, retry.Endpoints())
			}
		})
	}
}

func TestWarmStandbyWaitsForSurplusAndReleasedICEClaim(t *testing.T) {
	var unavailable netip.Addr
	a := recoveryAuthority(t, 3, &unavailable)
	extra, err := socketRequest(t, a, 2).ReserveOptional()
	if err != nil {
		t.Fatal(err)
	}
	defer extra.Close()
	req := socketRequest(t, a, 1)
	standby := netip.MustParseAddr("2001:db8::1")
	reserve := func() *Reservation {
		t.Helper()
		r, err := req.Reserve()
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	activate := func(r *Reservation) *Lease {
		t.Helper()
		l, err := r.Activate(standby)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = l.Close() })
		return l
	}
	lease := activate(reserve())
	if activate(reserve()).HostOnly().IsValid() {
		t.Fatal("ordinary standby spent the next receiver's opportunity")
	}
	pending := reserve()
	mux, release, err := lease.Claim()
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	extra.Close()
	if activate(pending).HostOnly().IsValid() {
		t.Fatal("standby changed an active ICE allocation")
	}
	release()
	retry := activate(reserve())
	if !lease.SameAllocation(retry) || retry.HostOnly() != standby || len(mux.GetListenAddresses()) != 1 {
		t.Fatalf("standby not recovered on a new snapshot: %v", retry.Endpoints())
	}
}

func TestWithdrawnStandbyClearsFailureAndCanReturn(t *testing.T) {
	standby := netip.MustParseAddr("2001:db8::1")
	unavailable := standby
	a := recoveryAuthority(t, 2, &unavailable)
	primary := netip.MustParseAddr("192.0.2.1")
	acquire := func(ip netip.Addr) *Lease {
		t.Helper()
		plan := AddressPlan{Primary: []netip.Addr{primary}, HostOnly: ip}
		l, err := a.AcquirePlan([16]byte{1}, 1, [16]byte{1}, plan)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = l.Close() })
		return l
	}
	initial := acquire(standby)
	if failures, _ := initial.BindFailures(); len(failures) != 1 || failures[0].Address != standby {
		t.Fatalf("expected one failed standby: %v", failures)
	}
	unavailable = netip.Addr{}
	withdrawn := acquire(netip.Addr{})
	if failures, _ := withdrawn.BindFailures(); len(failures) != 0 || withdrawn.HostOnly().IsValid() {
		t.Fatalf("withdrawn standby survived: failures=%v endpoints=%v", failures, withdrawn.Endpoints())
	}
	if retry := acquire(standby); !retry.SameAllocation(initial) || retry.HostOnly() != standby {
		t.Fatalf("standby did not return alongside the original primary: %v", retry.Endpoints())
	}
}

func TestSoleLANFallbackSurvivesFullCapacityUntilPrimaryCanBind(t *testing.T) {
	primary := netip.MustParseAddr("192.0.2.1")
	lan := netip.MustParseAddr("2001:db8::1")
	unavailable := primary
	a := recoveryAuthority(t, 2, &unavailable)
	held, err := socketRequest(t, a, 2).Reserve()
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	plan := AddressPlan{Primary: []netip.Addr{primary}, HostOnly: lan}
	acquire := func() *Lease {
		t.Helper()
		// Session 1 has a reservation, but session 2 needs LAN to start ICE.
		l, err := a.AcquirePlan([16]byte{2}, 1, [16]byte{1}, plan)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = l.Close() })
		return l
	}
	original := acquire()
	warm := original.Endpoints()
	unavailable = netip.Addr{}
	blocked := acquire()
	if !original.SameAllocation(blocked) || blocked.HostOnly() != lan || !slices.Equal(blocked.Endpoints(), warm) ||
		a.udpReserved != 1 || a.udpCount != 1 {
		t.Fatal("a retry displaced LAN or consumed an outstanding reservation")
	}
	held.Close()
	recovered := acquire()
	if !original.SameAllocation(recovered) || !slices.Equal(recovered.PrimaryAddresses(), plan.Primary) ||
		!slices.Equal(recovered.Endpoints()[1:], warm) || a.udpCount != 2 {
		t.Fatalf("lost LAN port during recovery: %v -> %v", warm, recovered.Endpoints())
	}
}

func TestReleaseOnlyHelpsCurrentPhysicalShortage(t *testing.T) {
	a := New(Config{UDPCapacity: 1})
	defer a.Close()
	r := socketRequest(t, a, 1)
	waiting := socketRequest(t, a, 2)
	held, err := r.Reserve()
	if err != nil {
		t.Fatal(err)
	}
	observed := waiting.Changes()
	if r.Shortage(observed) != 0 || waiting.Shortage(observed) != 1 {
		t.Fatal("releasing another path cannot resolve duplicate ownership")
	}
	held.Close()
	next, err := r.Reserve()
	if err != nil {
		t.Fatal(err)
	}
	defer next.Close()
	if waiting.Shortage(observed) != 0 {
		t.Fatal("stale pressure must not trigger another retirement")
	}
}

func TestPrimarySlotTransferPreservesReservationsAndCancellation(t *testing.T) {
	for _, finish := range []string{"activate", "cancel before release", "cancel after release"} {
		t.Run(finish, func(t *testing.T) {
			primary := netip.MustParseAddr("192.0.2.1")
			unavailable := primary
			a := recoveryAuthority(t, 3, &unavailable)
			res, err := socketRequest(t, a, 1).ReserveOptional()
			if err != nil {
				t.Fatal(err)
			}
			spare, err := res.Activate(netip.Addr{})
			if err != nil {
				t.Fatal(err)
			}
			plan := AddressPlan{Primary: []netip.Addr{primary}, HostOnly: netip.MustParseAddr("2001:db8::1")}
			lease, err := a.AcquirePlan([16]byte{2}, 1, [16]byte{2}, plan)
			if err != nil {
				t.Fatal(err)
			}
			defer lease.Close()
			unavailable = netip.Addr{}
			req, err := a.Request(lease.SessionID(), 1, lease.PathID(), plan)
			if err != nil {
				t.Fatal(err)
			}
			retry, err := req.Reserve()
			if err != nil {
				t.Fatal(err)
			}
			defer retry.Close()
			if retry.NeedsPrimarySlot() || retry.ReservePrimaryFrom(spare) {
				t.Fatal("free capacity should avoid retirement")
			}
			held, err := socketRequest(t, a, 3).Reserve()
			if err != nil {
				t.Fatal(err)
			}
			defer held.Close()
			if !retry.NeedsPrimarySlot() || !retry.ReservePrimaryFrom(spare) || a.udpReserved != 1 {
				t.Fatal("pending transfer must not count as a second physical slot")
			}
			if finish == "cancel before release" {
				retry.Close()
			}
			if err := spare.Close(); err != nil {
				t.Fatal(err)
			}
			if finish == "cancel after release" {
				retry.Close()
			}
			if finish == "activate" {
				if _, err := socketRequest(t, a, 4).Reserve(); !errors.Is(err, ErrCapacity) {
					t.Fatalf("competing waiter could steal the first primary slot: %v", err)
				}
				recovered, err := retry.Activate(plan.HostOnly)
				if err != nil {
					t.Fatal(err)
				}
				defer recovered.Close()
				if !lease.SameAllocation(recovered) || !slices.Equal(recovered.PrimaryAddresses(), plan.Primary) {
					t.Fatal("transfer did not restore primary on the original allocation")
				}
			} else if a.udpCount != 1 {
				t.Fatal("cancellation must leave the LAN fallback intact")
			}
			if a.udpReserved != 1 || len(a.reservations) != 1 || a.reservations[held.request.key] != held {
				t.Fatal("transfer leaked or displaced an existing reservation")
			}
		})
	}
}

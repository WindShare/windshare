package socketauthority

import (
	"errors"
	"net"
	"net/netip"
	"slices"
	"sync"
	"testing"

	"github.com/windshare/windshare/internal/testloopback"
)

type survivingSource struct{ ip netip.Addr }

func (s survivingSource) PreservesPrimary(ip netip.Addr) bool  { return ip == s.ip }
func (s survivingSource) PreservesHostOnly(ip netip.Addr) bool { return ip == s.ip }

func TestSelectedRouteRecoveryEndsOnlyItsOwnPortGrants(t *testing.T) {
	source := netip.MustParseAddr("192.0.2.1")
	a := New(Config{ListenPacket: testloopback.ListenPacketAs, ListenTCP: testloopback.ListenTCPAs})
	t.Cleanup(func() { _ = a.Close() })
	acquire := func(id byte) *Lease {
		t.Helper()
		l, err := a.Acquire([16]byte{id}, 1, [16]byte{1}, []netip.Addr{source})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = l.Close() })
		if err := l.PrepareTCP(); err != nil {
			t.Fatal(err)
		}
		_, release, err := l.Claim()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(release)
		return l
	}
	first, second := acquire(1), acquire(2)
	firstUDP, firstTCP := first.PrimaryEndpoints()
	secondUDP, secondTCP := second.PrimaryEndpoints()
	if len(firstUDP) != 1 || len(firstTCP) != 1 || len(secondUDP) != 1 || len(secondTCP) != 1 {
		t.Fatal("expected one UDP and one TCP binding per receiver")
	}
	selected := make(SelectionDecisions)
	selected.Recover(first.ActiveClaim())
	selected.Preserve(second.ActiveClaim(), source)
	changes := a.ReconcileBindings(survivingSource{source}, selected)
	if changes.Retired != 1 || changes.Retained != 1 || !first.Retired() || second.Retired() {
		t.Fatalf("recovery must be scoped to one owner: %+v", changes)
	}
	if !changes.Lost.Contains(1, firstUDP[0], false) || !changes.Lost.Contains(1, firstTCP[0], true) ||
		changes.Lost.Contains(1, secondUDP[0], false) || changes.Lost.Contains(1, secondTCP[0], true) {
		t.Fatalf("incorrect port ownership after recovery: %+v", changes)
	}
}

func TestPrunedSocketsKeepCapacityUntilClosedAndRebindOnRetry(t *testing.T) {
	primary, backup := netip.MustParseAddr("192.0.2.1"), netip.MustParseAddr("10.8.0.2")
	addresses := []netip.Addr{primary, backup}
	gate := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(gate) })
	defer unblock()
	blocked := newClosingTestSocket(gate)
	var binds int
	a := New(Config{
		UDPCapacity: 2, TCPCapacity: 2, ListenTCP: testloopback.ListenTCPAs,
		ListenPacket: func(network, address string) (net.PacketConn, error) {
			binds++
			if binds == 2 {
				return testAddressedPacket{blocked, net.UDPAddrFromAddrPort(netip.AddrPortFrom(backup, 12345))}, nil
			}
			return testloopback.ListenPacketAs(network, address)
		},
	})
	t.Cleanup(func() { _ = a.Close() })
	acquire := func() *Lease {
		t.Helper()
		lease, err := a.Acquire([16]byte{1}, 1, [16]byte{1}, addresses)
		if err != nil {
			t.Fatal(err)
		}
		if err := lease.PrepareTCP(); err != nil {
			t.Fatal(err)
		}
		return lease
	}
	l := acquire()
	t.Cleanup(func() { _ = l.Close() })
	udp, tcp := l.PrimaryEndpoints()
	_, release, err := l.Claim()
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	claim := l.ActiveClaim()
	selected := make(SelectionDecisions)
	selected.Preserve(claim, primary)
	changes := a.ReconcileBindings(survivingSource{primary}, selected)
	if changes.Retired != 0 || changes.Retained != 1 || !slices.Equal(changes.Pruned[claim], []netip.Addr{backup}) {
		t.Fatalf("unexpected reconciliation: %+v", changes)
	}
	receiveShutdown(t, blocked.closed)
	if _, err := a.Acquire([16]byte{1}, 2, [16]byte{2}, addresses[:1]); !errors.Is(err, ErrCapacity) {
		t.Fatalf("capacity returned before the old socket closed: %v", err)
	}
	a.mu.Lock()
	changed := a.changed
	a.mu.Unlock()
	unblock()
	receiveShutdown(t, changed)
	release()
	retry := acquire()
	defer retry.Close()
	gotUDP, gotTCP := retry.PrimaryEndpoints()
	if binds != 3 || len(gotUDP) != 2 || len(gotTCP) != 2 || gotUDP[0] != udp[0] || gotTCP[0] != tcp[0] {
		t.Fatalf("retry did not reuse only the surviving ports: binds=%d udp=%v tcp=%v", binds, gotUDP, gotTCP)
	}
	_, done, err := retry.Claim()
	if err != nil {
		t.Fatal(err)
	}
	defer done()
	a.ReconcileBindings(survivingSource{primary}, selected)
	if !retry.Retired() {
		t.Fatal("a previous provider's pair protected its successor")
	}
}

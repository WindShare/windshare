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
	changes := a.ReconcileBindings(survivingSource{primary}, PreservedSelections{claim: primary})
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
	a.ReconcileBindings(survivingSource{primary}, PreservedSelections{claim: primary})
	if !retry.Retired() {
		t.Fatal("a previous provider's pair protected its successor")
	}
}

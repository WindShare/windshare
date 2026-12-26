package socketauthority

import (
	"errors"
	"io"
	"net"
	"net/netip"
	"testing"

	"github.com/pion/logging"
)

func TestPathIsolationReferencesRetirementAndBounds(t *testing.T) {
	authority := New(Config{UDPCapacity: 2})
	defer authority.Close()
	addresses := []netip.Addr{netip.MustParseAddr("127.0.0.1")}
	first, err := authority.Acquire([16]byte{1}, 1, [16]byte{1}, addresses)
	if err != nil {
		t.Fatal(err)
	}
	same, err := authority.Acquire([16]byte{1}, 1, [16]byte{1}, addresses)
	if err != nil {
		t.Fatal(err)
	}
	if first.Endpoints()[0] != same.Endpoints()[0] {
		t.Fatal("path was rebound")
	}
	other, err := authority.Acquire([16]byte{1}, 1, [16]byte{2}, addresses)
	if err != nil {
		t.Fatal(err)
	}
	if first.Endpoints()[0] == other.Endpoints()[0] {
		t.Fatal("peer paths share socket")
	}
	if _, err = authority.Acquire([16]byte{1}, 1, [16]byte{3}, addresses); !errors.Is(err, ErrCapacity) {
		t.Fatal(err)
	}
	retained, err := first.Retain()
	if err != nil {
		t.Fatal(err)
	}
	mux, release, err := retained.Claim()
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = same.Claim(); err != ErrActive {
		t.Fatal(err)
	}
	if err = first.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err = first.Retain(); err != ErrClosed {
		t.Fatal(err)
	}
	conn, err := mux.GetConn("owned", net.UDPAddrFromAddrPort(same.Endpoints()[0]))
	if err != nil {
		t.Fatal(err)
	}
	_ = conn.Close()
	mux.RemoveConnByUfrag("owned")
	if _, err = mux.GetConn("x", &net.UDPAddr{IP: net.IPv4(1, 2, 3, 4), Port: 1}); err == nil {
		t.Fatal("foreign endpoint accepted")
	}
	release()
	release()
	authority.Retire(1)
	if _, err = same.Retain(); err != ErrRetired {
		t.Fatal(err)
	}
	if _, _, err = same.Claim(); err != ErrRetired {
		t.Fatal(err)
	}
	if _, err = authority.Acquire([16]byte{1}, 1, [16]byte{1}, addresses); err != ErrRetired {
		t.Fatal(err)
	}
	_ = retained.Close()
	_ = same.Close()
	_ = same.Close()
	_ = other.Close()
	next, err := authority.Acquire([16]byte{1}, 2, [16]byte{1}, addresses)
	if err != nil {
		t.Fatal(err)
	}
	if err = authority.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err = authority.Acquire([16]byte{1}, 2, [16]byte{2}, addresses); err != ErrClosed {
		t.Fatal(err)
	}
	if _, _, err = next.Claim(); err != ErrClosed {
		t.Fatal(err)
	}
	_ = next.Close()
}

func TestAllocationValidationAndCleanup(t *testing.T) {
	authority := New(Config{})
	defer authority.Close()
	for _, addresses := range [][]netip.Addr{nil, {netip.Addr{}}, {netip.IPv4Unspecified()}, {netip.MustParseAddr("224.0.0.1")}} {
		if _, err := authority.Acquire([16]byte{1}, 1, [16]byte{1}, addresses); err != ErrInvalid {
			t.Fatal(err)
		}
	}
	addresses := []netip.Addr{netip.MustParseAddr("127.0.0.1")}
	if _, err := authority.Acquire([16]byte{}, 1, [16]byte{1}, addresses); err != ErrInvalid {
		t.Fatal("zero session accepted", err)
	}
	if _, err := authority.Acquire([16]byte{1}, 0, [16]byte{1}, addresses); err != ErrInvalid {
		t.Fatal(err)
	}
	if _, err := authority.Acquire([16]byte{1}, 1, [16]byte{}, addresses); err != ErrInvalid {
		t.Fatal(err)
	}
	lease, err := authority.Acquire([16]byte{1}, 1, [16]byte{1}, addresses)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()
	if _, err = authority.Acquire([16]byte{1}, 1, [16]byte{1}, []netip.Addr{netip.MustParseAddr("127.0.0.2")}); err != ErrInvalid {
		t.Fatal(err)
	}
	var calls int
	var allocated net.PacketConn
	failing := New(Config{ListenPacket: func(network, address string) (net.PacketConn, error) {
		calls++
		if calls == 2 {
			return nil, errors.New("allocation refused")
		}
		var listenErr error
		allocated, listenErr = net.ListenPacket(network, address)
		return allocated, listenErr
	}})
	defer failing.Close()
	partial, err := failing.Acquire([16]byte{1}, 1, [16]byte{1}, []netip.Addr{netip.MustParseAddr("127.0.0.1"), netip.MustParseAddr("127.0.0.2")})
	if err != nil || len(partial.Endpoints()) != 1 || calls != 2 {
		t.Fatalf("healthy endpoint lost after second bind failed: calls=%d err=%v", calls, err)
	}
	if err := partial.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err = allocated.WriteTo([]byte("closed"), allocated.LocalAddr()); err == nil {
		t.Fatal("partial allocation leaked")
	}
	var absent *Lease
	if _, err = absent.Retain(); err != ErrInvalid {
		t.Fatal(err)
	}
	if _, _, err = absent.Claim(); err != ErrInvalid {
		t.Fatal(err)
	}
	if err = absent.Close(); err != nil {
		t.Fatal(err)
	}
}

type recordingMuxLogger struct {
	logging.LeveledLogger
	errors []string
	traces []string
}

func (l *recordingMuxLogger) Error(msg string)          { l.errors = append(l.errors, msg) }
func (l *recordingMuxLogger) Trace(msg string)          { l.traces = append(l.traces, msg) }
func (l *recordingMuxLogger) Errorf(f string, a ...any) { l.Error(f) }
func (l *recordingMuxLogger) Tracef(f string, a ...any) { l.Trace(f) }

func TestClosedPipeMuxWriteDowngradedToTrace(t *testing.T) {
	base := &recordingMuxLogger{}
	logger := closedPipeDropLogger{LeveledLogger: base}
	logger.Errorf("Failed to write packet: %v", io.ErrClosedPipe)
	logger.Errorf("Failed to write packet: %v", errors.New("real failure"))
	if len(base.traces) != 1 || len(base.errors) != 1 {
		t.Fatalf("traces=%q errors=%q", base.traces, base.errors)
	}
}

func TestHostOnlyLeaseRetainsPrimaryAndAccountsActualBinds(t *testing.T) {
	primary := netip.MustParseAddr("127.0.0.1")
	spare := netip.MustParseAddr("127.0.0.2")
	for _, tc := range []struct {
		name             string
		capacity         int
		failUDP, failTCP bool
		staleTunnel      bool
		wantUDP, wantTCP int
	}{
		{name: "no spare capacity", capacity: 1, wantUDP: 1, wantTCP: 1},
		{name: "failed extra UDP", capacity: 2, failUDP: true, wantUDP: 1, wantTCP: 1},
		{name: "failed extra TCP", capacity: 2, failTCP: true, wantUDP: 2, wantTCP: 1},
		{name: "both bound", capacity: 2, wantUDP: 2, wantTCP: 2},
		{name: "failed primary leaves recovery room", capacity: 2, staleTunnel: true, wantUDP: 1, wantTCP: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			binds := 0
			a := New(Config{UDPCapacity: tc.capacity, TCPCapacity: tc.capacity,
				ListenPacket: func(network, address string) (net.PacketConn, error) {
					binds++
					if network == "udp6" {
						return nil, errors.New("tunnel expired")
					}
					if tc.failUDP && address == "127.0.0.2:0" {
						return nil, errors.New("expired address")
					}
					return net.ListenPacket(network, "127.0.0.1:0")
				},
				ListenTCP: func(network, address string) (net.Listener, error) {
					if tc.failTCP && address == "127.0.0.2:0" {
						return nil, errors.New("expired address")
					}
					return net.Listen(network, "127.0.0.1:0")
				},
			})
			defer a.Close()
			plan := AddressPlan{Primary: []netip.Addr{primary}, HostOnly: spare}
			if tc.staleTunnel {
				plan.Primary = append(plan.Primary, netip.MustParseAddr("2001:db8::2"))
			}
			wantBinds := tc.capacity
			if tc.staleTunnel || tc.failUDP {
				wantBinds++
			}
			req, err := a.Request([16]byte{1}, 1, [16]byte{2}, plan)
			if err != nil {
				t.Fatal(err)
			}
			acquire := func() *Lease {
				res, err := req.Reserve()
				if err != nil {
					t.Fatal(err)
				}
				lease, err := res.Activate(plan.HostOnly)
				if err != nil {
					t.Fatal(err)
				}
				return lease
			}
			lease := acquire()
			if err := lease.PrepareTCP(); err != nil {
				t.Fatal(err)
			}
			retry := acquire()
			udp, tcp := lease.PrimaryEndpoints()
			if len(udp) != 1 || len(tcp) != 1 || lease.HostOnly().IsValid() != (tc.wantUDP == 2) {
				t.Fatalf("standby leaked into public discovery: udp=%v tcp=%v host=%v", udp, tcp, lease.HostOnly())
			}
			if !retry.SameAllocation(lease) || binds != wantBinds || len(lease.Endpoints()) != tc.wantUDP || len(lease.TCPEndpoints()) != tc.wantTCP || a.udpCount != tc.wantUDP || a.tcpCount != tc.wantTCP {
				t.Fatalf("binds=%d udp=%d tcp=%d", binds, a.udpCount, a.tcpCount)
			}
			_ = retry.Close()
			_ = lease.Close()
			if a.udpReserved != 0 || a.udpCount != 0 || a.tcpCount != 0 {
				t.Fatal("capacity leaked")
			}
		})
	}
}

func TestHostOnlyDoesNotSpendEssentialReserve(t *testing.T) {
	ip := netip.MustParseAddr("127.0.0.1")
	a := New(Config{UDPCapacity: 2, TCPCapacity: 2})
	defer a.Close()
	plan := AddressPlan{Primary: []netip.Addr{ip}, HostOnly: netip.MustParseAddr("127.0.0.2")}
	req, err := a.Request([16]byte{1}, 1, [16]byte{2}, plan)
	if err != nil {
		t.Fatal(err)
	}
	reserved, err := req.ReserveOptional()
	if err != nil {
		t.Fatal(err)
	}
	optional, err := reserved.Activate(plan.HostOnly)
	if err != nil {
		t.Fatal(err)
	}
	defer optional.Close()
	if err := optional.PrepareTCP(); err != nil {
		t.Fatal(err)
	}
	only, err := a.AcquirePlan([16]byte{2}, 1, [16]byte{2}, AddressPlan{HostOnly: ip})
	if err != nil {
		t.Fatal(err)
	}
	defer only.Close()
	if err := only.PrepareTCP(); err != nil || len(only.Endpoints()) != 1 || only.HostOnly() != ip {
		t.Fatal(err, only.Endpoints())
	}
}

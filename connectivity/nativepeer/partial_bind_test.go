package nativepeer

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"testing"

	"github.com/windshare/windshare/connectivity/iceconfig"
	"github.com/windshare/windshare/connectivity/icepolicy"
	"github.com/windshare/windshare/connectivity/networkstate"
	"github.com/windshare/windshare/connectivity/socketauthority"
)

func TestSerializedRetryRestoresPublicDiscoveryAfterLANFallback(t *testing.T) {
	gate, _, makeNative := newAdmissionFixture(t, 2)
	n := makeNative()
	state := &n.config.Monitor.(*testMonitor).state
	standby := netip.MustParseAddr("2001:db8::2")
	state.Addresses = append(state.Addresses, networkstate.Address{InterfaceIndex: 2, IP: standby})
	state.Routes = []networkstate.Route{{InterfaceIndex: 1, Family: 4}}
	config := testSocketConfig(0)
	listen := config.ListenPacket
	tries := 0
	config.ListenPacket = func(network, address string) (net.PacketConn, error) {
		if network == "udp4" {
			tries++
			if tries == 1 {
				return nil, errors.New("transient IPv4 failure")
			}
		}
		return listen(network, address)
	}
	n.config.Sockets = socketauthority.New(config)
	checkBudget := func(remaining float64) {
		t.Helper()
		gate.mu.Lock()
		defer gate.mu.Unlock()
		if gate.endpoints != remaining || gate.reservedSTUN != 0 {
			t.Fatalf("STUN remaining=%v held=%d, want %v unreserved", gate.endpoints, gate.reservedSTUN, remaining)
		}
	}
	unstarted, err := n.PrepareAttempt(t.Context(), request(1))
	if err != nil {
		t.Fatal(err)
	}
	unstarted.Close()
	checkBudget(STUNEndpointsPerWindow)
	var lanUDP, lanTCP netip.AddrPort
	for sequence := uint64(2); sequence <= 4; sequence++ {
		prepared, err := n.PrepareAttempt(t.Context(), request(sequence))
		if err != nil {
			t.Fatal(err)
		}
		pc, err := prepared.Start(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		lease := prepared.path.lease
		udp, tcp := lease.PrimaryEndpoints()
		if sequence == 2 {
			if len(udp)+len(tcp) != 0 || lease.HostOnly() != standby || prepared.profile.EndpointCount() != 0 {
				t.Fatal("LAN fallback used public discovery", udp, tcp, prepared.profile.URLs())
			}
			lanUDP, lanTCP = lease.Endpoints()[0], lease.TCPEndpoints()[0]
			checkBudget(STUNEndpointsPerWindow)
		} else {
			if tries != 2 || len(udp) != 1 || len(tcp) != 1 || udp[0].Addr() != state.Addresses[0].IP ||
				lease.Endpoints()[1] != lanUDP || lease.TCPEndpoints()[1] != lanTCP || prepared.profile.EndpointCount() != 2 {
				t.Fatal("missing recovery or warm port changed", tries, udp, tcp, prepared.profile.URLs())
			}
			checkBudget(STUNEndpointsPerWindow - 2*float64(sequence-2))
		}
		if err := pc.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestPartialBindSelectsSTUNFromSurvivingFamily(t *testing.T) {
	h := newHarness(t)
	h.monitor.state.Addresses = append(h.monitor.state.Addresses, networkstate.Address{InterfaceIndex: 2, IP: netip.MustParseAddr("2001:db8::1")})
	h.monitor.state.Routes = []networkstate.Route{{InterfaceIndex: 1, Family: 4}, {InterfaceIndex: 2, Family: 6}}
	entries := []icepolicy.Endpoint{{ID: "v4", URL: "stun:192.0.2.11:3478", Family: "any", Enabled: true, Trust: "reviewed"}}
	for i := range icepolicy.EndpointsPerWave {
		entries = append(entries, icepolicy.Endpoint{ID: fmt.Sprint(i), URL: fmt.Sprintf("stun:[2001:db8::%d]:3478", i+1),
			Family: "any", Enabled: true, Trust: "reviewed", Priority: 1})
	}
	pool, err := icepolicy.NewICEEndpointPool(entries)
	if err != nil {
		t.Fatal(err)
	}
	h.native.config.Pool = func() icepolicy.ICEEndpointPool { return pool }
	config := testSocketConfig(0)
	listen := config.ListenPacket
	config.ListenPacket = func(network, address string) (net.PacketConn, error) {
		if network == "udp6" {
			return nil, errors.New("IPv6 unavailable")
		}
		return listen(network, address)
	}
	h.native.config.Sockets = socketauthority.New(config)
	for i := range 3 {
		_, _ = h.native.NewPeerConnection(t.Context(), request(uint64(i+1)))
		if len(h.requests) != i+1 {
			t.Fatal("surviving IPv4 path did not reach provider")
		}
		if got := h.requests[i].ICE.DiscoveryServers(); !slices.Equal(got, []iceconfig.STUNServer{{Host: "192.0.2.11", Port: 3478}}) {
			t.Fatalf("attempt %d chose unreachable STUN: %v", i+1, got)
		}
	}
}

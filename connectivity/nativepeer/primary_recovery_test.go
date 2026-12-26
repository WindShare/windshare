package nativepeer

import (
	"errors"
	"net"
	"net/netip"
	"testing"

	pion "github.com/pion/webrtc/v4"

	"github.com/windshare/windshare/connectivity/networkstate"
	"github.com/windshare/windshare/connectivity/pionpeer"
	"github.com/windshare/windshare/connectivity/socketauthority"
	"github.com/windshare/windshare/connectivity/v2signal"
)

// Each healthy path holds one primary and one standby. The final slot is
// enough for a first attempt to keep its LAN fallback after a bind failure.
type primaryRecoveryFixture struct {
	n            *NativePeerConnectivity
	primaryDown  bool
	primaryBinds int
}

func newPrimaryRecoveryFixture(t *testing.T, capacity int) *primaryRecoveryFixture {
	t.Helper()
	_, _, makeNative := newAdmissionFixture(t, 1)
	f := &primaryRecoveryFixture{n: makeNative()}
	state := &f.n.config.Monitor.(*testMonitor).state
	state.Addresses = append(state.Addresses, networkstate.Address{InterfaceIndex: 1, IP: netip.MustParseAddr("2001:db8::1")})
	cfg := testSocketConfig(capacity)
	listen := cfg.ListenPacket
	cfg.ListenPacket = func(network, address string) (net.PacketConn, error) {
		if network == "udp4" {
			f.primaryBinds++
			if f.primaryDown {
				return nil, errors.New("primary unavailable")
			}
		}
		return listen(network, address)
	}
	f.n.config.Sockets = socketauthority.New(cfg)
	return f
}

func (f *primaryRecoveryFixture) attempt(t *testing.T, sequence uint64) *PreparedAttempt {
	t.Helper()
	req := request(sequence)
	if sequence > 1 {
		req.Binding.Purpose = v2signal.Recovery
	}
	p, err := f.n.PrepareAttempt(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	pc, err := p.Start(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if err := pc.Close(); err != nil {
		t.Fatal(err)
	}
	return p
}

func (f *primaryRecoveryFixture) fallback(t *testing.T) *socketauthority.Lease {
	t.Helper()
	f.primaryDown = true
	p := f.attempt(t, 1)
	f.primaryDown = false
	if p.profile.EndpointCount() != 0 || !p.path.lease.HostOnly().IsValid() || len(p.path.lease.PrimaryAddresses()) != 0 {
		t.Fatal("first attempt did not retain only LAN")
	}
	return p.path.lease
}

func (f *primaryRecoveryFixture) demand(t *testing.T) {
	t.Helper()
	req := request(1)
	if _, err := f.n.SetDemand(req.ProtocolSessionID, req.Binding.PeerPathID, true, false); err != nil {
		t.Fatal(err)
	}
}

func closedProvider(pc *pionpeer.Connection) bool {
	return pc.ConnectionState() == pion.PeerConnectionStateClosed
}

func TestLANFallbackReclaimsFirstPrimaryOnlyForActiveDownload(t *testing.T) {
	f := newPrimaryRecoveryFixture(t, 5)
	base := startAdmittedPath(t, f.n, 2, 1, v2signal.InitialConnectivity)
	extra := startAdmittedPath(t, f.n, 2, 2, v2signal.ThroughputExploration)
	lease := f.fallback(t)
	udp, tcp := lease.Endpoints()[0], lease.TCPEndpoints()[0]
	if browse := f.attempt(t, 2); browse.profile.EndpointCount() != 0 || closedProvider(extra) {
		t.Fatal("browsing displaced an admitted download")
	}
	f.demand(t)
	retry := f.attempt(t, 3)
	if !closedProvider(extra) || closedProvider(base) || retry.profile.EndpointCount() != 1 {
		t.Fatal("uncovered download did not recover public discovery from the extra path")
	}
	if !lease.SameAllocation(retry.path.lease) || lease.Endpoints()[1] != udp || lease.TCPEndpoints()[1] != tcp {
		t.Fatal("recovery replaced the LAN ports")
	}
}

func TestFailedPrimaryCannotRepeatedlyDisplaceDownloads(t *testing.T) {
	f := newPrimaryRecoveryFixture(t, 7)
	base := startAdmittedPath(t, f.n, 2, 1, v2signal.InitialConnectivity)
	a := startAdmittedPath(t, f.n, 2, 2, v2signal.ThroughputExploration)
	b := startAdmittedPath(t, f.n, 2, 3, v2signal.ThroughputExploration)
	f.fallback(t)
	f.demand(t)
	f.primaryDown = true
	before := f.primaryBinds
	if retry := f.attempt(t, 2); retry.profile.EndpointCount() != 0 || f.primaryBinds != before+1 || closedProvider(a) == closedProvider(b) {
		t.Fatal("expected a single yield and bind attempt despite a persistent failure")
	}
	f.primaryDown = false
	startAdmittedPath(t, f.n, 3, 1, v2signal.InitialConnectivity)
	startAdmittedPath(t, f.n, 4, 1, v2signal.InitialConnectivity)
	if retry := f.attempt(t, 3); retry.profile.EndpointCount() != 0 || closedProvider(base) || closedProvider(a) == closedProvider(b) {
		t.Fatal("repeat retry displaced another download")
	}
	f.n.CloseSession([16]byte{3})
	if retry := f.attempt(t, 4); retry.profile.EndpointCount() != 1 {
		t.Fatal("yield limit blocked natural recovery")
	}
}

func TestLANFallbackPreservesDirectCoverage(t *testing.T) {
	for _, tc := range []struct {
		name             string
		requesterCovered bool
	}{
		{"requester already connected", true},
		{"exploration is the last direct path", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newPrimaryRecoveryFixture(t, 7)
			base := startAdmittedPath(t, f.n, 2, 1, v2signal.InitialConnectivity)
			extra := startAdmittedPath(t, f.n, 2, 2, v2signal.ThroughputExploration)
			if tc.requesterCovered {
				startAdmittedPath(t, f.n, 1, 1, v2signal.InitialConnectivity)
			} else {
				startAdmittedPath(t, f.n, 3, 1, v2signal.InitialConnectivity)
			}
			lease := f.fallback(t)
			f.demand(t)
			if !tc.requesterCovered {
				// The base lease stays warm even though its provider is gone.
				if err := base.Close(); err != nil {
					t.Fatal(err)
				}
			}
			retry := f.attempt(t, 2)
			if closedProvider(extra) || !lease.SameAllocation(retry.path.lease) || retry.profile.EndpointCount() != 0 {
				t.Fatal("retry did not immediately reuse LAN while protecting existing direct paths")
			}
		})
	}
}

func TestLANFallbackPrefersUnadmittedExplorationAtStart(t *testing.T) {
	f := newPrimaryRecoveryFixture(t, 7)
	startAdmittedPath(t, f.n, 2, 1, v2signal.InitialConnectivity)
	extra := startAdmittedPath(t, f.n, 2, 2, v2signal.ThroughputExploration)
	probe := attemptFor(2)
	probe.Binding.PeerPathID = v2signal.PeerPathID{3}
	probe.Binding.Purpose = v2signal.ThroughputExploration
	pending, err := f.n.NewPeerConnection(t.Context(), probe)
	if err != nil {
		t.Fatal(err)
	}
	defer pending.Close()
	f.fallback(t)
	f.demand(t)
	retry := request(2)
	retry.Binding.Purpose = v2signal.Recovery
	abandoned, err := f.n.PrepareAttempt(t.Context(), retry)
	if err != nil {
		t.Fatal(err)
	}
	abandoned.Close()
	if closedProvider(pending) || closedProvider(extra) {
		t.Fatal("abandoned preparation displaced a provider")
	}
	if p := f.attempt(t, 3); !closedProvider(pending) || closedProvider(extra) || p.profile.EndpointCount() != 1 {
		t.Fatal("retry failed to recover using the unadmitted path")
	}
}

package nativepeer

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"sync/atomic"
	"testing"
	"time"

	pion "github.com/pion/webrtc/v4"
	"github.com/windshare/windshare/connectivity/networkstate"
	"github.com/windshare/windshare/connectivity/pionpeer"
	"github.com/windshare/windshare/connectivity/reachability"
	"github.com/windshare/windshare/connectivity/socketauthority"
	"github.com/windshare/windshare/core/session/protocolsession"
)

type recoveryGateway struct {
	mappedGateway
	creates atomic.Int32
}

func (g *recoveryGateway) Create(ctx context.Context, req reachability.Request) reachability.LeaseResult {
	g.creates.Add(1)
	return g.mappedGateway.Create(ctx, req)
}

// Leave the maintenance loop stopped so a periodic tick cannot hide a missing wake.
func expectMaintenanceWake(t *testing.T, n *NativePeerConnectivity, want bool) {
	t.Helper()
	select {
	case <-n.maintWake:
		if !want {
			t.Error("unexpected maintenance wake")
		}
	default:
		if want {
			t.Error("missing maintenance wake")
		}
	}
}

func TestRecoveredPrimaryWakesGatewayMaintenance(t *testing.T) {
	for _, tc := range []struct {
		name                               string
		udp, lateTCP, refreshDuringConnect bool
		initialMappings                    int32
	}{
		{name: "UDP and TCP", udp: true, initialMappings: 2},
		{name: "TCP during preparation", initialMappings: 3},
		{name: "TCP during provider creation", lateTCP: true, initialMappings: 3},
		{name: "demand refresh during provider creation", lateTCP: true, refreshDuringConnect: true, initialMappings: 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			n := h.native
			defer n.Close(t.Context())
			gw := &recoveryGateway{}
			n.config.Reachability = reachability.New(reachability.Config{Now: n.config.Now, Gateways: []reachability.Gateway{gw}})
			vpn := netip.MustParseAddr("192.0.2.2")
			h.monitor.state.Addresses = append(h.monitor.state.Addresses, networkstate.Address{IP: vpn, InterfaceIndex: 2, Class: networkstate.ClassVPN})
			cfg := testSocketConfig(0)
			udp, tcp := cfg.ListenPacket, cfg.ListenTCP
			available := false
			cfg.ListenPacket = func(network, address string) (net.PacketConn, error) {
				if tc.udp && !available && netip.MustParseAddrPort(address).Addr() == vpn {
					return nil, errors.New("VPN unavailable")
				}
				return udp(network, address)
			}
			cfg.ListenTCP = func(network, address string) (net.Listener, error) {
				if !available && netip.MustParseAddrPort(address).Addr() == vpn {
					return nil, errors.New("VPN listener unavailable")
				}
				return tcp(network, address)
			}
			n.config.Sockets = socketauthority.New(cfg)
			req := request(1)
			n.config.Connect = func(base pion.Configuration, config pionpeer.AttemptConfig) (*pionpeer.Connection, error) {
				if tc.lateTCP && len(h.requests) == 1 {
					available = true
				}
				h.requests = append(h.requests, config)
				pc, err := pionpeer.NewPeerConnection(base, config)
				if tc.refreshDuringConnect && len(h.requests) == 2 {
					// An unrelated refresh can be the first observer of the new listener.
					_, _ = n.SetDemand(req.ProtocolSessionID, req.Binding.PeerPathID, true, false)
					expectMaintenanceWake(t, n, true)
				}
				return pc, err
			}
			attempt := func(sequence uint64) {
				t.Helper()
				pc, err := n.NewPeerConnection(t.Context(), request(sequence))
				if err != nil {
					t.Fatal(err)
				}
				if err := pc.Close(); err != nil {
					t.Fatal(err)
				}
			}
			_, _ = n.SetDemand(req.ProtocolSessionID, req.Binding.PeerPathID, true, false)
			attempt(1)
			expectMaintenanceWake(t, n, true)
			n.Maintain(t.Context())
			h.now = h.now.Add(reachability.DefaultHeadStart)
			n.Maintain(t.Context())
			warm := gw.creates.Load()
			if warm != tc.initialMappings {
				t.Fatalf("initial mappings=%d, want %d", warm, tc.initialMappings)
			}
			available = !tc.lateTCP
			attempt(2)
			if !h.requests[0].SocketLease.SameAllocation(h.requests[1].SocketLease) {
				t.Fatal("retry replaced the original lease")
			}
			expectMaintenanceWake(t, n, !tc.refreshDuringConnect)
			// Reconcile without a periodic demand refresh to prove late TCP was published.
			n.reconcileReachability(t.Context())
			if gw.creates.Load() != warm {
				t.Fatal("recovery skipped the ordinary ICE head start")
			}
			attempt(3)
			expectMaintenanceWake(t, n, false)
			h.now = h.now.Add(reachability.DefaultHeadStart)
			n.reconcileReachability(t.Context())
			if gw.creates.Load() != 4 || gw.deletes.Load() != 0 || len(n.config.Reachability.Facts()) != 4 {
				t.Fatalf("creates=%d deletes=%d facts=%v", gw.creates.Load(), gw.deletes.Load(), n.config.Reachability.Facts())
			}
		})
	}
}

func TestTCPRecoveryWithoutNewMappingDemandStaysIdle(t *testing.T) {
	for _, mode := range []string{"browse", "direct", "expired", "no gateway", "host only"} {
		t.Run(mode, func(t *testing.T) {
			h := newHarness(t)
			n := h.native
			defer n.Close(t.Context())
			if mode != "no gateway" {
				n.config.Reachability = reachability.New(reachability.Config{Now: n.config.Now, Gateways: []reachability.Gateway{&mappedGateway{}}})
			}
			ip := h.monitor.state.Addresses[0].IP
			if mode == "host only" {
				ip = netip.MustParseAddr("2001:db8::2")
				h.monitor.state.Addresses = append(h.monitor.state.Addresses, networkstate.Address{InterfaceIndex: 2, IP: ip})
				h.monitor.state.Routes = []networkstate.Route{{InterfaceIndex: 1, Family: 4}}
			}
			cfg := testSocketConfig(0)
			listen := cfg.ListenTCP
			available := false
			cfg.ListenTCP = func(network, address string) (net.Listener, error) {
				if !available && netip.MustParseAddrPort(address).Addr() == ip {
					return nil, errors.New("listener unavailable")
				}
				return listen(network, address)
			}
			n.config.Sockets = socketauthority.New(cfg)
			req := request(1)
			if mode == "expired" {
				if _, ok := n.ApplyControl(req.ProtocolSessionID, controlBytes(t, 1, protocolsession.PeerPathDemand, time.Second)); !ok {
					t.Fatal("remote demand rejected")
				}
			} else if _, err := n.SetDemand(req.ProtocolSessionID, req.Binding.PeerPathID, mode != "browse", false); err != nil {
				t.Fatal(err)
			}
			_, _ = n.NewPeerConnection(t.Context(), req)
			if len(h.requests) != 1 || len(h.requests[0].SocketLease.TCPEndpoints()) != len(h.monitor.state.Addresses)-1 {
				t.Fatal("expected one missing TCP listener")
			}
			if mode == "direct" {
				n.SetAdmitted(req.ProtocolSessionID, req.Binding.PeerPathID, true)
			}
			select {
			case <-n.maintWake:
			default:
			}
			available = true
			h.now = h.now.Add(time.Second)
			_, _ = n.NewPeerConnection(t.Context(), request(2))
			if len(h.requests) != 2 || len(h.requests[1].SocketLease.TCPEndpoints()) != len(h.monitor.state.Addresses) {
				t.Fatal("missing TCP recovery")
			}
			expectMaintenanceWake(t, n, false)
		})
	}
}

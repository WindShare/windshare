package nativepeer

import (
	"errors"
	"net"
	"testing"

	"github.com/windshare/windshare/connectivity/pionpeer"
	"github.com/windshare/windshare/connectivity/reachability"
	"github.com/windshare/windshare/connectivity/socketauthority"
	"github.com/windshare/windshare/connectivity/v2signal"
	"github.com/windshare/windshare/core/session/protocolsession"
)

func TestSenderAdmissionEndsWithProvider(t *testing.T) {
	for _, mode := range []string{"warm", "recovered TCP", "network change", "idle", "expired"} {
		t.Run(mode, func(t *testing.T) {
			h := newHarness(t)
			n := h.native
			gw := &recoveryGateway{}
			n.config.Reachability = reachability.New(reachability.Config{Now: n.config.Now, Gateways: []reachability.Gateway{gw}})
			tcpAvailable := mode != "recovered TCP"
			if !tcpAvailable {
				cfg := testSocketConfig(0)
				listen := cfg.ListenTCP
				cfg.ListenTCP = func(network, address string) (net.Listener, error) {
					if !tcpAvailable {
						return nil, net.ErrClosed
					}
					return listen(network, address)
				}
				n.config.Sockets = socketauthority.New(cfg)
			}
			first := request(1)
			session := first.ProtocolSessionID
			if _, ok := n.ApplyControl(session, controlBytes(t, 1, protocolsession.PeerPathDemand, ControlLifetime)); !ok {
				t.Fatal("sender rejected content demand")
			}
			pc := h.startProvider(t, first)
			if (len(h.requests[0].SocketLease.TCPEndpoints()) != 0) != tcpAvailable {
				t.Fatal("unexpected initial TCP availability")
			}
			expectMaintenanceWake(t, n, true)
			n.SetAdmitted(session, first.Binding, true)
			n.Maintain(t.Context())
			h.now = h.now.Add(reachability.DefaultHeadStart)
			n.Maintain(t.Context())
			expectMaintenanceWake(t, n, false)
			if gw.creates.Load() != 0 {
				t.Fatal("healthy direct provider started gateway discovery")
			}

			switch mode {
			case "idle":
				n.ApplyControl(session, controlBytes(t, 2, protocolsession.PeerPathDemand, 0))
			case "expired":
				h.now = h.now.Add(ControlLifetime)
			case "network change":
				h.monitor.state.ResumeSequence++
				n.Maintain(t.Context())
			}
			if err := pc.Close(); err != nil {
				t.Fatal(err)
			}
			tcpAvailable = true
			retry := request(2)
			retry.Binding.Purpose = v2signal.Recovery
			h.startProvider(t, retry)
			cfg := h.requests[1]
			if same := cfg.SocketLease.SameAllocation(h.requests[0].SocketLease); same != (mode != "network change") {
				t.Fatalf("unexpected allocation reuse: %v", same)
			}
			// A delayed acceptance for the old binding cannot admit the retry.
			n.SetAdmitted(session, first.Binding, true)
			active := mode != "idle" && mode != "expired"
			expectMaintenanceWake(t, n, active)
			n.reconcileReachability(t.Context())
			if gw.creates.Load() != 0 {
				t.Fatal("retry skipped the ordinary ICE head start")
			}
			h.now = h.now.Add(reachability.DefaultHeadStart)
			n.reconcileReachability(t.Context())
			want := 0
			if active {
				want = 2 // Both UDP and TCP are eligible on this gateway.
			}
			if got := len(cfg.CurrentMappings()); got != want || int(gw.creates.Load()) != want {
				t.Fatalf("live candidates=%d creates=%d want=%d", got, gw.creates.Load(), want)
			}
			if active {
				path := n.paths[pathKey{session, retry.Binding.PeerPathID}]
				select {
				case change := <-path.changes:
					if !change.LocalMappingReady || change.NetworkGenerationID != cfg.NetworkGenerationID {
						t.Fatalf("missing current mapping notice: %+v", change)
					}
				default:
					t.Fatal("missing mapping notice")
				}
			}
		})
	}
}

func TestWarmRetryKeepsLeasesButSelectsItsOwnMapping(t *testing.T) {
	h := newHarness(t)
	n := h.native
	gw := &recoveryGateway{}
	n.config.Reachability = reachability.New(reachability.Config{Now: n.config.Now, Gateways: []reachability.Gateway{gw}})
	first, next := request(1), request(2)
	session := first.ProtocolSessionID
	n.ApplyControl(session, controlBytes(t, 1, protocolsession.PeerPathDemand, ControlLifetime))
	pc := h.startProvider(t, first)
	n.Maintain(t.Context())
	h.now = h.now.Add(reachability.DefaultHeadStart)
	n.Maintain(t.Context())
	pair := func(protocol string) pionpeer.Event {
		return pionpeer.Event{Pair: &pionpeer.PairFacts{LocalAddress: "8.8.8.8", LocalPort: 4242, Protocol: protocol}}
	}
	old := h.requests[0]
	old.Observe(pair("udp"))
	n.SetAdmitted(session, first.Binding, true)
	if err := pc.Close(); err != nil {
		t.Fatal(err)
	}
	// The unselected TCP mapping is still in its cleanup grace period.
	h.startProvider(t, next)
	current := h.requests[1]
	if len(current.MappedEndpoints) != 2 || len(old.CurrentMappings()) != 0 {
		t.Fatal("only the successor should be able to advertise the warm gateway leases")
	}
	current.Observe(pair("tcp"))
	old.Observe(pair("udp"))
	n.SetAdmitted(session, next.Binding, true)
	n.SetAdmitted(session, first.Binding, false)
	h.now = h.now.Add(reachability.DefaultGrace + reachability.DefaultHeadStart)
	n.Maintain(t.Context())
	facts := n.config.Reachability.Facts()
	if len(facts) != 1 || facts[0].Endpoint.Protocol != reachability.TCP || gw.creates.Load() != 2 || gw.deletes.Load() != 1 {
		t.Fatalf("successor lost its selected lease: facts=%v creates=%d deletes=%d", facts, gw.creates.Load(), gw.deletes.Load())
	}
}

func TestLateWarmStartCannotDisplaceAdmittedOwner(t *testing.T) {
	_, _, makeNative := newAdmissionFixture(t, 0)
	n := makeNative()
	if err := startActual(t, n, 1).Close(); err != nil {
		t.Fatal(err)
	}
	late, err := n.PrepareAttempt(t.Context(), request(2))
	if err != nil {
		t.Fatal(err)
	}
	defer late.Close()
	winner := request(3)
	pc, err := n.NewPeerConnection(t.Context(), winner)
	if err != nil {
		t.Fatal(err)
	}
	defer pc.Close()
	n.SetAdmitted(winner.ProtocolSessionID, winner.Binding, true)
	if _, err := late.Start(t.Context()); !errors.Is(err, socketauthority.ErrActive) {
		t.Fatalf("late start should find the ports occupied, got %v", err)
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if !late.path.connected() {
		t.Fatal("failed warm start erased the winning admission")
	}
}

package peerset

import (
	"context"
	"net"
	"net/netip"
	"slices"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	pion "github.com/pion/webrtc/v4"
	"github.com/windshare/windshare/connectivity/nativepeer"
	"github.com/windshare/windshare/connectivity/networkstate"
	"github.com/windshare/windshare/connectivity/pionpeer"
	"github.com/windshare/windshare/connectivity/reachability"
	"github.com/windshare/windshare/connectivity/socketauthority"
	"github.com/windshare/windshare/connectivity/v2signal"
	"github.com/windshare/windshare/core/session/protocolsession"
)

func TestChangedExitWakesWarmRecoveryAfterExhaustedWave(t *testing.T) {
	t.Run("immediate", func(t *testing.T) { testWarmRecovery(t, AttemptsPerWindow) })
	t.Run("after shared budget refill", func(t *testing.T) { testWarmRecovery(t, AttemptsPerWave) })
}

func testWarmRecovery(t *testing.T, attempts int) {
	synctest.Test(t, func(t *testing.T) {
		v4, v6 := netip.MustParseAddr("192.0.2.1"), netip.MustParseAddr("2001:db8::2")
		source := &mutableNetworkSource{state: networkstate.State{
			Addresses: []networkstate.Address{{IP: v4, InterfaceIndex: 1}, {IP: v6, InterfaceIndex: 2}},
			Routes: []networkstate.Route{{Family: 4, InterfaceIndex: 1},
				{Family: 6, InterfaceIndex: 2, Gateway: netip.MustParseAddr("fe80::1%2")}},
		}}
		cfg := supervisionSocketConfig()
		listen := cfg.ListenPacket
		var ready atomic.Bool
		cfg.ListenPacket = func(network, address string) (net.PacketConn, error) {
			if network == "udp6" && !ready.Load() {
				return nil, net.ErrClosed
			}
			return listen(network, address)
		}
		sockets := socketauthority.New(cfg)
		defer sockets.Close()
		leases := make(chan *socketauthority.Lease, AttemptsPerWindow)
		native := newTestNative(t, nativepeer.Config{
			Sockets: sockets, Monitor: networkstate.NewMonitor(source, time.Nanosecond),
			Reachability: reachability.New(reachability.Config{Now: time.Now}),
			Connect: func(base pion.Configuration, config pionpeer.AttemptConfig) (*pionpeer.Connection, error) {
				leases <- config.SocketLease
				return pionpeer.NewPeerConnection(base, config)
			},
		})
		defer native.Close(t.Context())
		budget := NewBudget(time.Now())
		budget.attempts = float64(attempts)
		owner, err := newTestPeerSet(t, Config{Budget: budget})
		if err != nil {
			t.Fatal(err)
		}
		session := protocolsession.ProtocolSessionID{1}
		path, err := owner.Open(t.Context(), PathConfig{
			SessionID: session, Demand: ContentDemand, Native: native, Content: newTestLaneOwner(),
			Start: func(ctx context.Context, binding v2signal.Binding) (Attempt, error) {
				pc, err := native.NewPeerConnection(ctx, nativepeer.AttemptRequest{ProtocolSessionID: session, Binding: binding})
				if err != nil {
					return nil, err
				}
				attempt := newAttempt()
				if ready.Load() {
					attempt.admit()
				} else {
					_ = pc.Close()
					_ = attempt.Close()
				}
				return attempt, nil
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer path.Close()
		// Exhaust the wave before even one shared token can refill.
		const refill = RefillWindow / AttemptsPerWindow
		time.Sleep(refill / 2)
		synctest.Wait()
		if len(leases) != AttemptsPerWave || path.mappingDemand() {
			t.Fatalf("expected idle ports between waves, got %d starts", len(leases))
		}
		first := <-leases
		if first.ActiveClaim() != nil || !slices.Equal(first.PrimaryAddresses(), []netip.Addr{v4}) {
			t.Fatal("expected only an idle IPv4 binding")
		}
		for range AttemptsPerWave - 1 {
			if !first.SameAllocation(<-leases) {
				t.Fatal("failed attempts replaced the warm ports")
			}
		}
		port := first.Endpoints()[0]
		ready.Store(true)
		source.mu.Lock()
		source.state.Routes[1].Gateway = netip.MustParseAddr("fe80::2%2")
		source.mu.Unlock()
		native.Maintain(t.Context())
		time.Sleep(time.Nanosecond)
		native.Maintain(t.Context())
		synctest.Wait()
		if attempts == AttemptsPerWave {
			if len(leases) != 0 {
				t.Fatal("a new exit bypassed the shared budget")
			}
			time.Sleep(refill / 2)
			synctest.Wait()
		}
		if len(leases) != 1 || !signalled(path.Ready()) {
			t.Fatalf("changed IPv6 exit did not admit exactly one warm retry, got %d retries", len(leases))
		}
		retry := <-leases
		if !retry.SameAllocation(first) || !slices.Contains(retry.Endpoints(), port) ||
			!slices.Contains(retry.PrimaryAddresses(), v6) || retry.ActiveClaim() == nil {
			t.Fatal("recovery lost the IPv4 port, missed IPv6 or interrupted the new provider")
		}
	})
}

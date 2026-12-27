package gateway

import (
	"context"
	"encoding/binary"
	"errors"
	"net/netip"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/windshare/windshare/connectivity/hostaddress"
	"github.com/windshare/windshare/connectivity/networkstate"
	r "github.com/windshare/windshare/connectivity/reachability"
)

// Each count describes a separate DHCP server. Warm the cache so these
// scenarios don't depend on the timing of the initial default-router probe.
func provisionedPCP(t *testing.T, counts ...byte) *discoveredPCP {
	t.Helper()
	var options DHCPOptions
	var host byte
	for _, count := range counts {
		options.V4 = append(options.V4, count*4)
		for range count {
			host++
			options.V4 = append(options.V4, 192, 168, 1, host)
		}
	}
	_, gateways := dualStackGateways(t, options)
	p := gateways[0].(*discoveredPCP)
	p.DiscoverRouters(r.DefaultRouterFallback)
	synctest.Wait()
	return p
}

func provisionedServer(host byte) netip.AddrPort {
	return netip.AddrPortFrom(netip.AddrFrom4([4]byte{192, 168, 1, host}), controlPort)
}

func TestPCPGrantTracksItsAdmittedRoute(t *testing.T) {
	for _, tc := range []struct {
		name   string
		groups []byte
		keep   bool
	}{
		{"default router", nil, true},
		{"DHCP server at the same IP", []byte{1}, false},
		{"DHCP aliases", []byte{2}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := provisionedPCP(t, tc.groups...)
				p.fallback.Exchange = func(_ context.Context, _ netip.Addr, _ netip.AddrPort, body []byte) ([]byte, error) {
					return pcpResponse(body), nil
				}
				a := r.New(r.Config{Gateways: []r.Gateway{p}})
				defer a.Close(t.Context())
				d := r.Demand{ID: "download", Endpoint: request().Endpoint, Content: true, Until: time.Now().Add(r.DefaultDemandTTL)}
				if err := a.SetDemand(d); err != nil {
					t.Fatal(err)
				}
				a.Reconcile(t.Context(), nil)
				time.Sleep(r.DefaultHeadStart)
				a.Reconcile(t.Context(), nil)
				if len(a.Facts()) != 1 {
					t.Fatal("missing PCP grant")
				}
				selected := a.Facts()[0].MappingBinding
				a.Withdraw(d.ID)
				var observer networkstate.Observer
				after := dualStackDiscoverySnapshot(&observer)
				state := after.State()
				state.Routes = append(state.Routes, networkstate.Route{InterfaceIndex: 7, Family: 4, Gateway: provisionedServer(9).Addr(), Metric: 30})
				before, _ := observer.Observe(state, time.Now())
				kept := a.RetainMappingRoutes(hostaddress.PlanFor(after).TransitionFrom(hostaddress.PlanFor(before)))
				if kept.Preserves(selected) != tc.keep || len(a.Facts()) != 0 {
					t.Fatal("a discovery address became authority for an unrelated lease or published an idle grant")
				}
				eligible := a.MappingsForSelection([]r.Endpoint{d.Endpoint})
				if (len(eligible) == 1) != tc.keep {
					t.Fatal("only the surviving default grant is eligible during grace", eligible)
				}
			})
		})
	}
}

func delayedPCPResponse(ctx context.Context, body []byte, delay time.Duration) ([]byte, error) {
	select {
	case <-time.After(delay):
		return pcpResponse(body), nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func TestPCPServerAddressSelection(t *testing.T) {
	for _, tc := range []struct {
		name      string
		groups    []byte
		responder byte
		delay     time.Duration
	}{
		{"single fast", []byte{1}, 1, 20 * time.Millisecond},
		{"preferred fast", []byte{2}, 1, 20 * time.Millisecond},
		{"preferred fast among six", []byte{6}, 1, 20 * time.Millisecond},
		{"preferred delayed", []byte{2}, 1, 1250 * time.Millisecond},
		{"preferred among six", []byte{6}, 1, 400 * time.Millisecond},
		{"only alternate", []byte{2}, 2, 20 * time.Millisecond},
		{"slow alternate", []byte{2}, 2, 850 * time.Millisecond},
		{"last alternate", []byte{6}, 6, 20 * time.Millisecond},
		{"next independent server", []byte{2, 1}, 3, 20 * time.Millisecond},
		{"all silent", []byte{8}, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := provisionedPCP(t, tc.groups...)
				var mu sync.Mutex
				var sends []byte
				var due time.Time
				active, peak := 0, 0
				p.fallback.Exchange = func(ctx context.Context, _ netip.Addr, dst netip.AddrPort, body []byte) ([]byte, error) {
					host := dst.Addr().As4()[3]
					mu.Lock()
					sends = append(sends, host)
					active++
					peak = max(peak, active)
					if host == 3 && len(tc.groups) > 1 && active > 1 {
						t.Error("independent servers overlapped")
					}
					// A retransmission on the original socket can still read
					// the reply to the first packet at its original due time.
					if host == tc.responder && due.IsZero() {
						due = time.Now().Add(tc.delay)
					}
					arrival := due
					mu.Unlock()
					defer func() { mu.Lock(); active--; mu.Unlock() }()
					if host == tc.responder {
						return delayedPCPResponse(ctx, body, time.Until(arrival))
					}
					<-ctx.Done()
					return nil, ctx.Err()
				}
				start := time.Now()
				leaseResult := p.Create(t.Context(), request())
				lease, err := leaseResult.Lease, leaseResult.Err
				elapsed := time.Since(start)
				mu.Lock()
				defer mu.Unlock()
				if active != 0 || peak > 2 || elapsed > r.DefaultOperationTimeout {
					t.Fatalf("active=%d peak=%d elapsed=%v sends=%v", active, peak, elapsed, sends)
				}
				if tc.responder == 0 {
					if !errors.Is(err, context.DeadlineExceeded) || elapsed != r.DefaultOperationTimeout {
						t.Fatalf("silent server: %v after %v, sends=%v", err, elapsed, sends)
					}
					return
				}
				want := provisionedServer(tc.responder)
				if err != nil || lease.GatewayID != want.String() || !time.Now().Equal(due) {
					t.Fatalf("winner=%s err=%v elapsed=%v sends=%v", lease.GatewayID, err, elapsed, sends)
				}
				if tc.responder == 1 && tc.delay == 20*time.Millisecond && len(sends) != 1 {
					t.Fatalf("unnecessary extra sends: %v", sends)
				}
				if tc.delay > time.Second && peak != 2 {
					t.Fatal("preferred address was not listening alongside the alternate")
				}
			})
		})
	}
}

func TestPCPServerSkipsDelayOnHardFailure(t *testing.T) {
	for _, delay := range []time.Duration{0, 850 * time.Millisecond} {
		t.Run(delay.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				// Two immediate rejections leave the whole window for the
				// next address, even with silent alternates behind it.
				p := provisionedPCP(t, 6)
				p.fallback.Exchange = func(ctx context.Context, _ netip.Addr, dst netip.AddrPort, body []byte) ([]byte, error) {
					switch dst.Addr().As4()[3] {
					case 1, 2:
						return nil, r.ErrUnavailable
					case 3:
						return delayedPCPResponse(ctx, body, delay)
					default:
						<-ctx.Done()
						return nil, ctx.Err()
					}
				}
				start := time.Now()
				leaseResult := p.Create(t.Context(), request())
				lease, err := leaseResult.Lease, leaseResult.Err
				if err != nil || lease.GatewayID != provisionedServer(3).String() || time.Since(start) != delay {
					t.Fatalf("winner=%s elapsed=%v err=%v", lease.GatewayID, time.Since(start), err)
				}
			})
		})
	}
}

func TestPCPServerPromotesLiveAlternate(t *testing.T) {
	const slowReply = 850 * time.Millisecond
	for _, tc := range []struct {
		name        string
		rejectAfter time.Duration
	}{
		{"before stagger", 490 * time.Millisecond},
		{"after stagger", 510 * time.Millisecond},
		{"near next stagger", 950 * time.Millisecond},
		{"preferred silent", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := provisionedPCP(t, 3)
				start := time.Now()
				var bSends int
				var bStart, cStart time.Duration
				p.fallback.Exchange = func(ctx context.Context, _ netip.Addr, dst netip.AddrPort, body []byte) ([]byte, error) {
					switch dst.Addr().As4()[3] {
					case 1:
						if tc.rejectAfter > 0 {
							time.Sleep(tc.rejectAfter)
							return nil, r.ErrUnavailable
						}
					case 2:
						bSends++
						bStart = time.Since(start)
						return delayedPCPResponse(ctx, body, slowReply)
					case 3:
						cStart = time.Since(start)
					}
					<-ctx.Done()
					return nil, ctx.Err()
				}
				leaseResult := p.Create(t.Context(), request())
				lease, err := leaseResult.Lease, leaseResult.Err
				elapsed := time.Since(start)
				if bSends != 1 || cStart <= bStart {
					t.Fatalf("B sent %d times, B started at %v, C at %v", bSends, bStart, cStart)
				}
				if tc.rejectAfter == 0 {
					// A still owns the preferred slot. B and C share the rest.
					wantC := pcpAlternateDelay + (r.DefaultOperationTimeout-pcpAlternateDelay)/2
					if bStart != pcpAlternateDelay || cStart != wantC || elapsed != r.DefaultOperationTimeout || !errors.Is(err, context.DeadlineExceeded) {
						t.Fatalf("B=%v C=%v elapsed=%v err=%v", bStart, cStart, elapsed, err)
					}
					return
				}
				if bStart != min(tc.rejectAfter, pcpAlternateDelay) || cStart != bStart+pcpAlternateDelay {
					t.Fatalf("promotion changed the stagger: B=%v C=%v", bStart, cStart)
				}
				if elapsed != bStart+slowReply || err != nil || lease.GatewayID != provisionedServer(2).String() {
					t.Fatalf("B=%v winner=%s elapsed=%v err=%v", bStart, lease.GatewayID, elapsed, err)
				}
			})
		})
	}
}

func TestPCPServerAcceptsGrantDuringRotation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := provisionedPCP(t, 3)
		p.fallback.Exchange = func(ctx context.Context, _ netip.Addr, dst netip.AddrPort, body []byte) ([]byte, error) {
			switch dst.Addr().As4()[3] {
			case 2:
				// The socket has already read a valid reply when the scheduler
				// cancels the alternate to make room for the next address.
				<-ctx.Done()
				return pcpResponse(body), nil
			case 3:
				t.Error("started a third probe despite a confirmed grant")
			}
			<-ctx.Done()
			return nil, ctx.Err()
		}
		leaseResult := p.Create(t.Context(), request())
		lease, err := leaseResult.Lease, leaseResult.Err
		if err != nil || lease.GatewayID != provisionedServer(2).String() {
			t.Fatalf("winner=%s err=%v", lease.GatewayID, err)
		}
	})
}

func TestPCPServerOwnsOneMapping(t *testing.T) {
	for _, tc := range []struct {
		name        string
		addresses   byte
		winner      byte
		lateSuccess byte
	}{
		{name: "duplicate success", addresses: 2, winner: 2, lateSuccess: 1},
		{name: "invalid then valid", addresses: 2, winner: 2},
		{name: "invalid then duplicate success", addresses: 3, winner: 3, lateSuccess: 2},
		{name: "all invalid", addresses: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := provisionedPCP(t, tc.addresses)
				var mu sync.Mutex
				var nonce [12]byte
				var deletes, renewals, creates []byte
				p.fallback.Exchange = func(ctx context.Context, _ netip.Addr, dst netip.AddrPort, body []byte) ([]byte, error) {
					host := dst.Addr().As4()[3]
					reply := pcpResponse(body)
					mu.Lock()
					if len(creates) == 0 {
						nonce = [12]byte(body[24:36])
					}
					if nonce != [12]byte(body[24:36]) {
						t.Error("mapping nonce changed")
					}
					switch {
					case binary.BigEndian.Uint32(body[4:8]) == 0:
						deletes = append(deletes, host)
						mu.Unlock()
						return reply, nil
					case binary.BigEndian.Uint16(body[42:44]) != 0:
						renewals = append(renewals, host)
						mu.Unlock()
						return reply, nil
					}
					creates = append(creates, host)
					mu.Unlock()
					if host == tc.lateSuccess {
						// The original reply is already in flight when the
						// alternate wins. Its mapping must survive cancellation.
						<-ctx.Done()
					} else if host != tc.winner {
						binary.BigEndian.PutUint16(reply[42:44], 0)
					}
					return reply, nil
				}
				leaseResult := p.Create(t.Context(), request())
				lease, err := leaseResult.Lease, leaseResult.Err
				if len(creates) != int(tc.addresses) {
					t.Fatalf("unexpected attempts: %v", creates)
				}
				if tc.winner == 0 {
					if err == nil || len(deletes) != 1 {
						t.Fatalf("err=%v deletes=%v creates=%v", err, deletes, creates)
					}
					return
				}
				if err != nil || len(deletes) != 0 || lease.GatewayID != provisionedServer(tc.winner).String() {
					t.Fatalf("winner=%s err=%v deletes=%v creates=%v", lease.GatewayID, err, deletes, creates)
				}
				leaseResult = p.Renew(t.Context(), request(), lease)
				renewed, err := leaseResult.Lease, leaseResult.Err
				if err != nil {
					t.Fatal(err)
				}
				if err := p.Delete(t.Context(), request(), renewed); err != nil {
					t.Fatal(err)
				}
				if len(renewals) != 1 || renewals[0] != tc.winner || len(deletes) != 1 || deletes[0] != tc.winner {
					t.Fatalf("wrong owner: renewals=%v deletes=%v", renewals, deletes)
				}
			})
		})
	}
}

func TestPCPServerCancellationRetiresBothAddresses(t *testing.T) {
	for _, event := range []string{"withdraw", "network change"} {
		t.Run(event, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := provisionedPCP(t, 4, 1)
				a := r.New(r.Config{Gateways: []r.Gateway{p}})
				defer a.Close(t.Context())
				demand := r.Demand{ID: "download", Endpoint: request().Endpoint, Until: time.Now().Add(r.DefaultDemandTTL), Content: true}
				if err := a.SetDemand(demand); err != nil {
					t.Fatal(err)
				}
				a.Reconcile(t.Context(), nil)
				time.Sleep(r.DefaultHeadStart)

				var mu sync.Mutex
				var sends, stopped, deletes int
				var canceledAt time.Time
				p.fallback.Exchange = func(ctx context.Context, _ netip.Addr, dst netip.AddrPort, body []byte) ([]byte, error) {
					if binary.BigEndian.Uint32(body[4:8]) == 0 {
						if ctx.Err() != nil {
							t.Error("cleanup inherited the canceled demand")
						}
						deletes++
						return pcpResponse(body), nil
					}
					mu.Lock()
					sends++
					mu.Unlock()
					if dst.Addr().As4()[3] == 2 {
						canceledAt = time.Now()
						if event == "withdraw" {
							a.Withdraw(demand.ID)
						} else {
							a.Retire(demand.Endpoint.Generation)
						}
					}
					<-ctx.Done()
					mu.Lock()
					stopped++
					mu.Unlock()
					// Retiring a network can race with replies already read
					// from both sockets. At most one grant may reach cleanup.
					if event == "network change" {
						return pcpResponse(body), nil
					}
					return nil, ctx.Err()
				}
				result := a.Reconcile(t.Context(), func(r.Fact) { t.Error("retired mapping published") })
				if result.FallbackPending || len(a.Facts()) != 0 || sends != 2 || stopped != 2 || !time.Now().Equal(canceledAt) {
					t.Fatalf("sends=%d stopped=%d elapsed after cancellation=%v fallback=%v", sends, stopped, time.Since(canceledAt), result.FallbackPending)
				}
				wantDeletes := 0
				if event == "network change" {
					wantDeletes = 1
				}
				if deletes != wantDeletes {
					t.Fatalf("got %d revocations, want %d", deletes, wantDeletes)
				}
			})
		})
	}
}

func TestPCPServerAvoidsLastMomentSends(t *testing.T) {
	for _, tc := range []struct {
		name      string
		addresses byte
		budget    time.Duration
	}{
		{"retry", 1, pcpRetransmitAfter + 10*time.Millisecond},
		{"alternate", 2, 10 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := provisionedPCP(t, tc.addresses)
				calls := 0
				p.fallback.Exchange = func(ctx context.Context, _ netip.Addr, _ netip.AddrPort, _ []byte) ([]byte, error) {
					calls++
					<-ctx.Done()
					return nil, ctx.Err()
				}
				ctx, cancel := context.WithTimeout(t.Context(), tc.budget)
				defer cancel()
				start := time.Now()
				if err := p.Create(ctx, request()).Err; !errors.Is(err, context.DeadlineExceeded) || time.Since(start) != tc.budget || calls != 1 {
					t.Fatalf("calls=%d elapsed=%v err=%v", calls, time.Since(start), err)
				}
			})
		})
	}
}

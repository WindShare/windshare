package gateway

import (
	"context"
	"encoding/binary"
	"net/netip"
	"testing"
	"testing/synctest"
	"time"

	r "github.com/windshare/windshare/connectivity/reachability"
)

func TestPCPInterruptedRollbackPreservesOnlyRemainingTime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const (
			window = time.Second
			pause  = window / 4
		)
		p := provisionedPCP(t, 1, 1)
		a := r.New(r.Config{Gateways: []r.Gateway{p}})
		defer a.Close(t.Context())
		if err := a.SetDemand(r.Demand{ID: "udp", Endpoint: request().Endpoint, Content: true, Until: time.Now().Add(r.DefaultDemandTTL)}); err != nil {
			t.Fatal(err)
		}
		a.Reconcile(t.Context(), nil)
		time.Sleep(r.DefaultHeadStart)
		start := time.Now()
		first, cancel := context.WithTimeout(t.Context(), window)
		defer cancel()
		var grants, deletes, independent int
		p.fallback.Exchange = func(ctx context.Context, _ netip.Addr, dst netip.AddrPort, body []byte) ([]byte, error) {
			if dst == provisionedServer(2) {
				independent++
				<-ctx.Done()
				return nil, ctx.Err()
			}
			if binary.BigEndian.Uint32(body[4:8]) == 0 {
				deletes++
				cancel()
				return nil, r.ErrUnavailable
			}
			grants++
			time.Sleep(pause)
			reply := pcpResponse(body)
			clear(reply[42:44])
			return reply, nil
		}
		if a.Reconcile(first, nil).FallbackPending || independent != 0 || first.Err() == nil {
			t.Fatal("canceled caller continued probing", independent)
		}
		// Demand survives the caller. The gap between workers still counts
		// against the original deadline even with a longer-lived parent.
		time.Sleep(pause)
		a.Reconcile(t.Context(), nil)
		if elapsed := time.Since(start); elapsed != window || grants != 1 || deletes != 1 || independent != 1 {
			t.Fatalf("elapsed=%v grants=%d deletes=%d independent=%d", elapsed, grants, deletes, independent)
		}
	})
}

func TestPCPWindowExpiryRetainsDeferredServer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const hold = 2 * r.DefaultOperationTimeout
		p := provisionedPCP(t, 1, 1)
		var grants int
		p.fallback.Exchange = func(_ context.Context, _ netip.Addr, dst netip.AddrPort, body []byte) ([]byte, error) {
			if dst != provisionedServer(1) {
				t.Error("untried server started after cutoff", dst)
			}
			if binary.BigEndian.Uint32(body[4:8]) == 0 {
				return nil, r.ErrUnavailable
			}
			grants++
			reply := pcpResponse(body)
			if grants == 1 {
				clear(reply[42:44])
				binary.BigEndian.PutUint32(reply[4:8], uint32(hold/time.Second))
			}
			return reply, nil
		}
		a := r.New(r.Config{Gateways: []r.Gateway{p}, Observe: func(e r.Event) {
			if e.CreationHold > 0 {
				// The deadline can pass between committing the hold and
				// dispatching the next server, even in a single worker.
				time.Sleep(r.DefaultOperationTimeout)
			}
		}})
		defer a.Close(t.Context())
		if err := a.SetDemand(r.Demand{ID: "udp", Endpoint: request().Endpoint, Content: true, Until: time.Now().Add(r.DefaultDemandTTL)}); err != nil {
			t.Fatal(err)
		}
		a.Reconcile(t.Context(), nil)
		time.Sleep(r.DefaultHeadStart)
		start := time.Now()
		a.Reconcile(t.Context(), nil)
		if grants != 1 || len(a.Facts()) != 0 {
			t.Fatal("unexpected lease during hold", grants, a.Facts())
		}
		time.Sleep(time.Until(start.Add(hold)))
		a.Reconcile(t.Context(), nil)
		if grants != 2 || len(a.Facts()) != 1 {
			t.Fatal("expired probe window lost deferred recovery", grants, a.Facts())
		}
	})
}

func TestPCPRollbackDoesNotWaitForSibling(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const grantDelay = 100 * time.Millisecond
		p := provisionedPCP(t, 1, 1)
		var held r.Event
		var grants, deletes, independent int
		p.fallback.Exchange = func(ctx context.Context, _ netip.Addr, dst netip.AddrPort, body []byte) ([]byte, error) {
			if r.Protocol(body[36]) == r.TCP {
				<-ctx.Done()
				return nil, ctx.Err()
			}
			if dst == provisionedServer(2) {
				if binary.BigEndian.Uint32(body[4:8]) != 0 {
					independent++
					if held.GatewayID != provisionedServer(1).String() || held.CreationHold != r.DefaultLeaseTTL {
						t.Error("missing evidence before independent write", held)
					}
				}
				return pcpResponse(body), nil
			}
			if binary.BigEndian.Uint32(body[4:8]) == 0 {
				deletes++
				return nil, r.ErrUnavailable
			}
			grants++
			time.Sleep(grantDelay)
			reply := pcpResponse(body)
			clear(reply[42:44])
			return reply, nil
		}
		a := r.New(r.Config{Gateways: []r.Gateway{p}, Observe: func(e r.Event) {
			if e.CreationHold > 0 {
				held = e
			}
		}})
		defer a.Close(t.Context())
		for id, protocol := range map[string]r.Protocol{"udp": r.UDP, "tcp": r.TCP} {
			endpoint := request().Endpoint
			endpoint.Protocol = protocol
			if err := a.SetDemand(r.Demand{ID: id, Endpoint: endpoint, Content: true, Until: time.Now().Add(r.DefaultDemandTTL)}); err != nil {
				t.Fatal(err)
			}
		}
		a.Reconcile(t.Context(), nil)
		time.Sleep(r.DefaultHeadStart)
		start := time.Now()
		var readyAfter time.Duration
		result := a.Reconcile(t.Context(), func(f r.Fact) {
			readyAfter = time.Since(start)
		})
		// TCP still owns its full window. Only the pass, never UDP publication,
		// should have to wait for the silent sibling.
		if elapsed := time.Since(start); elapsed != r.DefaultOperationTimeout || readyAfter != grantDelay || result.FallbackPending {
			t.Fatalf("pass=%v UDP ready=%v fallback pending=%v", elapsed, readyAfter, result.FallbackPending)
		}
		facts := a.Facts()
		if len(facts) != 1 || facts[0].Endpoint.Protocol != r.UDP || facts[0].GatewayID != provisionedServer(2).String() ||
			grants != 1 || deletes != 1 || independent != 1 {
			t.Fatalf("facts=%v grants=%d deletes=%d independent=%d", facts, grants, deletes, independent)
		}
	})
}

func TestPCPExpiredGrantKeepsIndependentServers(t *testing.T) {
	for _, mode := range []string{"creation", "renewal"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const leaseTTL = 8 * time.Second
				p := provisionedPCP(t, 1, 1, 1)
				expire := mode == "creation"
				var probes []netip.AddrPort
				p.fallback.Exchange = func(_ context.Context, _ netip.Addr, dst netip.AddrPort, pkt []byte) ([]byte, error) {
					probes = append(probes, dst)
					if dst == provisionedServer(1) {
						// The time spent probing the first server counts against the
						// publication window of the next grant in the same operation.
						time.Sleep(600 * time.Millisecond)
						return nil, r.ErrUnavailable
					}
					reply := pcpResponse(pkt)
					if dst == provisionedServer(2) && expire {
						delay := 500 * time.Millisecond
						if mode == "renewal" {
							delay = time.Second
						}
						time.Sleep(delay)
						binary.BigEndian.PutUint32(reply[4:8], 1)
					}
					return reply, nil
				}
				a := r.New(r.Config{Gateways: []r.Gateway{p}, LeaseTTL: leaseTTL})
				defer a.Close(t.Context())
				if err := a.SetDemand(r.Demand{ID: "udp", Endpoint: request().Endpoint, Content: true, Until: time.Now().Add(r.DefaultDemandTTL)}); err != nil {
					t.Fatal(err)
				}
				a.Reconcile(t.Context(), nil)
				time.Sleep(r.DefaultHeadStart)
				step := func() bool { return a.Reconcile(t.Context(), nil).FallbackPending }
				pending := step()
				if mode == "renewal" {
					expire = true
					time.Sleep(leaseTTL / 2)
					if !step() || len(a.Facts()) != 0 {
						t.Fatal("expired renewal did not wake independent fallback", probes, a.Facts())
					}
					pending = step()
				}
				facts := a.Facts()
				if pending || len(facts) != 1 || facts[0].GatewayID != provisionedServer(3).String() {
					t.Fatal("independent PCP server was not used", probes, facts)
				}
				if mode == "creation" && len(probes) != 3 {
					t.Fatal("expired grant rewound the probe window", probes)
				}
			})
		})
	}
}

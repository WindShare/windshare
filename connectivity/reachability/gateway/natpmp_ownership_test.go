package gateway

import (
	"context"
	"encoding/binary"
	"net/netip"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	r "github.com/windshare/windshare/connectivity/reachability"
)

func pmpDemand() r.Demand {
	return r.Demand{ID: "path", Endpoint: request().Endpoint, Until: time.Now().Add(r.DefaultDemandTTL), Content: true}
}

func preparePMP(t *testing.T, a *r.Authority, d r.Demand) {
	t.Helper()
	if err := a.SetDemand(d); err != nil {
		t.Fatal(err)
	}
	a.Reconcile(t.Context(), nil)
	time.Sleep(r.DefaultHeadStart)
}

func TestNATPMPReboundEndpointOwnsCleanup(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*r.Endpoint, *NATPMP)
	}{
		{"same mapping", nil},
		{"other port", func(e *r.Endpoint, _ *NATPMP) { e.Local = netip.MustParseAddrPort("192.168.1.2:4001") }},
		{"other address", func(e *r.Endpoint, _ *NATPMP) { e.Local = netip.MustParseAddrPort("192.168.1.3:4000") }},
		{"other protocol", func(e *r.Endpoint, _ *NATPMP) { e.Protocol = r.TCP }},
		{"other router", func(_ *r.Endpoint, p *NATPMP) { p.Server = provisionedServer(9) }},
		{"other egress", func(e *r.Endpoint, p *NATPMP) { e.Egress, p.Egress = "8", "8" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var oldDeletes, newDeletes atomic.Int32
				client := func(deletes *atomic.Int32) *NATPMP {
					return &NATPMP{Egress: request().Endpoint.Egress, Server: provisionedServer(1),
						Exchange: func(_ context.Context, _ netip.Addr, _ netip.AddrPort, body []byte) ([]byte, error) {
							if len(body) == 12 && binary.BigEndian.Uint32(body[8:]) == 0 {
								deletes.Add(1)
							}
							return pmpResponse(body), nil
						}}
				}
				a := r.New(r.Config{Gateways: []r.Gateway{client(&oldDeletes)}})
				defer a.Close(t.Context())
				d := pmpDemand()
				grant := func() {
					t.Helper()
					preparePMP(t, a, d)
					a.Reconcile(t.Context(), nil)
					if facts := a.Facts(); len(facts) != 1 || facts[0].Endpoint != d.Endpoint {
						t.Fatal("missing mapping", facts)
					}
				}
				grant()
				a.Withdraw(d.ID)
				d.Endpoint.Generation++
				next := client(&newDeletes)
				if tc.change != nil {
					tc.change(&d.Endpoint, next)
				}
				a.SetGateways(d.Endpoint.Generation, []r.Gateway{next})
				grant()
				time.Sleep(r.DefaultGrace - r.DefaultHeadStart)
				a.Reconcile(t.Context(), nil)
				wantOld := int32(0)
				if tc.change != nil {
					wantOld = 1
				}
				if oldDeletes.Load() != wantOld || newDeletes.Load() != 0 || len(a.Facts()) != 1 {
					t.Fatalf("wrong cleanup at grace deadline: old=%d new=%d facts=%v", oldDeletes.Load(), newDeletes.Load(), a.Facts())
				}
				a.Withdraw(d.ID)
				time.Sleep(r.DefaultGrace)
				a.Reconcile(t.Context(), nil)
				if oldDeletes.Load() != wantOld || newDeletes.Load() != 1 {
					t.Fatalf("wrong final cleanup: old=%d new=%d", oldDeletes.Load(), newDeletes.Load())
				}
			})
		})
	}
}

func TestNATPMPRetirementOverlapsSuccessor(t *testing.T) {
	for _, tc := range []struct {
		name                string
		deleteFirst, reject bool
	}{
		{"delete in flight", true, false},
		{"grant in flight", false, false},
		{"failed replacement", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				d := pmpDemand()
				port := d.Endpoint.Local.Port()
				var deletes, creates, independent atomic.Int32
				unblock := make(chan struct{})
				p := &NATPMP{Egress: d.Endpoint.Egress, Server: provisionedServer(1)}
				p.Exchange = func(_ context.Context, _ netip.Addr, _ netip.AddrPort, body []byte) ([]byte, error) {
					switch {
					case len(body) == 2:
					case binary.BigEndian.Uint16(body[4:6]) != port:
						independent.Add(1)
					case binary.BigEndian.Uint32(body[8:]) == 0:
						if deletes.Add(1) == 1 && tc.deleteFirst {
							<-unblock
						}
					case creates.Add(1) == 2:
						if !tc.deleteFirst {
							<-unblock
						}
						if tc.reject {
							return nil, r.ErrUnavailable
						}
					}
					return pmpResponse(body), nil
				}
				cfg := r.Config{Gateways: []r.Gateway{p}}
				old := r.New(cfg)
				preparePMP(t, old, d)
				old.Reconcile(t.Context(), nil)
				old.Retire(d.Endpoint.Generation)
				next := old.Successor(cfg)
				defer next.Close(t.Context())
				d.Endpoint.Generation++
				sibling := d
				sibling.ID = "sibling"
				sibling.Endpoint.Local = netip.AddrPortFrom(d.Endpoint.Local.Addr(), port+1)
				if err := next.SetDemand(sibling); err != nil {
					t.Fatal(err)
				}
				preparePMP(t, next, d)
				if tc.deleteFirst {
					go old.Close(t.Context())
					synctest.Wait()
					go next.Reconcile(t.Context(), nil)
				} else {
					go next.Reconcile(t.Context(), nil)
					synctest.Wait()
					go old.Close(t.Context())
				}
				synctest.Wait()
				// One conflicting operation must wait. The other port can finish.
				overlap := creates.Load()+deletes.Load() != 2 || independent.Load() != 1
				close(unblock)
				synctest.Wait()
				if overlap {
					t.Fatal("conflicting writes overlapped or unrelated port was stalled")
				}
				wantDeletes, wantFacts := int32(0), 2
				if tc.deleteFirst || tc.reject {
					wantDeletes = 1
				}
				if tc.reject {
					wantFacts = 1
				}
				if creates.Load() != 2 || deletes.Load() != wantDeletes || len(next.Facts()) != wantFacts {
					t.Fatalf("unexpected handoff: creates=%d deletes=%d facts=%v", creates.Load(), deletes.Load(), next.Facts())
				}
			})
		})
	}
}

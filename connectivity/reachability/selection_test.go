package reachability

import (
	"context"
	"net/netip"
	"testing"
	"testing/synctest"
	"time"
)

type scopedGateway struct {
	fakeGateway
	preference func(Request) Preference
}

func (g *scopedGateway) Preference(req Request) Preference { return g.preference(req) }

func TestIPv4FallbackDoesNotWaitForSlowIPv6(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		first := &fakeGateway{create: func(ctx context.Context, req Request) (Lease, error) {
			if req.Endpoint.Local.Addr().Is6() {
				<-ctx.Done()
				return Lease{}, ctx.Err()
			}
			return Lease{}, ErrUnavailable
		}}
		v4 := &scopedGateway{preference: func(req Request) Preference {
			if req.Endpoint.Local.Addr().Is4() {
				return Alternate
			}
			return Inapplicable
		}}
		a := New(Config{Gateways: []Gateway{v4, first}})
		defer a.Close(t.Context())
		one := testDemand(time.Now())
		two := one
		two.Endpoint.Local = netip.MustParseAddrPort("[2001:4860::1]:4001")
		two.ID = "v6"
		for _, d := range []Demand{one, two} {
			if err := a.SetDemand(d); err != nil {
				t.Fatal(err)
			}
		}
		a.Reconcile(t.Context(), nil)
		time.Sleep(DefaultHeadStart)
		started := time.Now()
		a.Reconcile(t.Context(), func(f Fact) {
			if f.Endpoint != one.Endpoint || !time.Now().Equal(started) {
				t.Error("late or inapplicable fallback", f)
			}
		})
		if v4.creates != 1 || first.creates != 2 || time.Since(started) != DefaultOperationTimeout {
			t.Fatal(v4.creates, first.creates, time.Since(started))
		}
	})
}

func TestLongGatewayPlanYieldsAndResumes(t *testing.T) {
	now := time.Now()
	bad := &fakeGateway{create: func(context.Context, Request) (Lease, error) { return Lease{}, ErrUnavailable }}
	good := &fakeGateway{}
	var plan []Gateway
	for range maxStepsPerPass {
		plan = append(plan, bad)
	}
	a := New(Config{Now: func() time.Time { return now }, Gateways: append(plan, good)})
	defer a.Close(t.Context())
	if err := a.SetDemand(testDemand(now)); err != nil {
		t.Fatal(err)
	}
	a.Reconcile(t.Context(), nil)
	now = now.Add(DefaultHeadStart)
	if !a.Reconcile(t.Context(), nil).FallbackPending || good.creates != 0 {
		t.Fatal("did not yield at pass limit")
	}
	if a.Reconcile(t.Context(), nil).FallbackPending || good.creates != 1 || bad.creates != maxStepsPerPass {
		t.Fatal("lost gateway cursor")
	}
}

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
				return Compatibility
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

func TestSlowGatewayYieldsPassWithoutCompoundingTimeouts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		slow := &fakeGateway{create: func(ctx context.Context, _ Request) (Lease, error) {
			<-ctx.Done()
			return Lease{}, ctx.Err()
		}}
		good := &fakeGateway{}
		a := New(Config{Gateways: []Gateway{slow, slow, good}})
		defer a.Close(t.Context())
		if err := a.SetDemand(testDemand(time.Now())); err != nil {
			t.Fatal(err)
		}
		a.Reconcile(t.Context(), nil)
		time.Sleep(DefaultHeadStart)
		started := time.Now()
		res := a.Reconcile(t.Context(), nil)
		if !res.FallbackPending || slow.creates != 1 || good.creates != 0 || time.Since(started) != DefaultOperationTimeout {
			t.Fatalf("res=%+v slow=%d good=%d elapsed=%s", res, slow.creates, good.creates, time.Since(started))
		}
		// New demand arriving between passes is registered before the slow chain finishes.
		other := testDemand(time.Now())
		other.ID = "second-peer"
		other.Endpoint.Local = netip.MustParseAddrPort("192.168.1.5:4001")
		if err := a.SetDemand(other); err != nil {
			t.Fatal(err)
		}
		res = a.Reconcile(t.Context(), nil)
		if !res.FallbackPending || slow.creates != 2 || good.creates != 0 {
			t.Fatalf("second pass res=%+v slow=%d good=%d", res, slow.creates, good.creates)
		}
		// Pass 3 finishes the first peer immediately while the newly registered
		// second peer begins its own bounded step in parallel.
		pass3 := time.Now()
		var firstReady time.Time
		res = a.Reconcile(t.Context(), func(f Fact) {
			if f.Endpoint == testDemand(pass3).Endpoint {
				firstReady = time.Now()
			}
		})
		if !res.FallbackPending || good.creates != 1 || slow.creates != 3 || !firstReady.Equal(pass3) {
			t.Fatalf("third pass res=%+v good=%d slow=%d firstReady=%s", res, good.creates, slow.creates, firstReady.Sub(pass3))
		}
	})
}

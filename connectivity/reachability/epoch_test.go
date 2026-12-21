package reachability

import (
	"context"
	"net/netip"
	"testing"
	"time"
)

func TestRestartInvalidatesOlderGatewayFacts(t *testing.T) {
	now := time.Unix(1000, 0)
	g := &fakeGateway{create: func(_ context.Context, request Request) LeaseResult {
		lease := testLease(request)
		lease.Renewal = ReapplyMapping
		lease.GrantEpoch = 100
		return Granted(lease)
	}, renew: func(_ context.Context, request Request, old Lease) LeaseResult {
		lease := testLease(request)
		lease.Renewal = ReapplyMapping
		lease.GrantEpoch = 1
		result := Granted(lease)
		if old.GrantEpoch > lease.GrantEpoch {
			result.Restart = &ServerRestart{GatewayID: lease.GatewayID, ObservedEpoch: lease.GrantEpoch}
		}
		return result
	}}
	a := New(Config{Now: func() time.Time { return now }, Gateways: []Gateway{g}, LeaseTTL: 20 * time.Second})
	first := testDemand(now)
	second := first
	second.ID = "second"
	second.Endpoint.Local = netip.MustParseAddrPort("192.168.1.5:4001")
	for _, d := range []Demand{first, second} {
		if err := a.SetDemand(d); err != nil {
			t.Fatal(err)
		}
	}
	a.Reconcile(context.Background(), nil)
	now = now.Add(DefaultHeadStart)
	a.Reconcile(context.Background(), nil)
	now = now.Add(10 * time.Second)
	a.Reconcile(context.Background(), nil)
	if len(a.Facts()) != 2 || g.renews != 2 {
		t.Fatal("gateway restart did not reacquire all old resources")
	}
	a.Reconcile(context.Background(), nil)
	if g.renews != 2 {
		t.Fatal("fresh epoch invalidated by sibling renewal")
	}
	a.Close(context.Background())
}

func TestFailedRenewalScopesResetToGatewayAndEgress(t *testing.T) {
	now := time.Unix(1000, 0)
	observer := testDemand(now)
	same := observer
	same.ID = "same"
	same.Endpoint.Protocol = TCP
	otherRouter := same
	otherRouter.ID = "other router"
	otherRouter.Endpoint.Local = netip.MustParseAddrPort("192.168.1.6:4000")
	otherEgress := same
	otherEgress.ID = "other egress"
	otherEgress.Endpoint.Egress = "8"

	g := &fakeGateway{
		create: func(_ context.Context, req Request) LeaseResult {
			lease := testLease(req)
			lease.Renewal = ReapplyMapping
			lease.GrantEpoch = 1
			switch req.Endpoint {
			case observer.Endpoint:
				lease.Lifetime = 20 * time.Second
			case otherRouter.Endpoint:
				lease.GatewayID = "other"
			}
			return Granted(lease)
		},
		renew: func(_ context.Context, req Request, old Lease) LeaseResult {
			if req.Endpoint != observer.Endpoint {
				// A sibling may already have started a recovery in this pass.
				return Failed(ErrUnavailable)
			}
			result := Lost(ErrLeaseLost)
			// The old TCP grant has the same numeric epoch as the new reading,
			// but was confirmed before this operation sampled both clocks.
			result.Restart = &ServerRestart{GatewayID: old.GatewayID, BeforeEpoch: 11, ObservedEpoch: 1}
			return result
		},
	}
	var reset Event
	a := New(Config{Now: func() time.Time { return now }, Gateways: []Gateway{g}, Observe: func(e Event) {
		if e.ServerRestarted {
			reset = e
		}
	}})
	defer a.Close(t.Context())
	for _, d := range []Demand{observer, same, otherRouter, otherEgress} {
		if err := a.SetDemand(d); err != nil {
			t.Fatal(err)
		}
	}
	a.Reconcile(t.Context(), nil)
	now = now.Add(DefaultHeadStart)
	a.Reconcile(t.Context(), nil)
	if len(a.Facts()) != 4 {
		t.Fatal("initial leases missing", a.Facts())
	}
	now = now.Add(10 * time.Second)
	a.Reconcile(t.Context(), nil)
	facts := a.Facts()
	if len(facts) != 2 || reset.GatewayID != "router" || reset.ServerEpoch != 1 {
		t.Fatal("wrong reset scope or diagnostics", facts, reset)
	}
	for _, f := range facts {
		if f.Endpoint != otherRouter.Endpoint && f.Endpoint != otherEgress.Endpoint {
			t.Fatal("old grant survived reset", f)
		}
	}
}

func TestDiscoveryCompletingDuringProbeIsNotLost(t *testing.T) {
	now := time.Unix(1000, 0)
	started := make(chan struct{})
	release := make(chan struct{})
	g := &fakeGateway{create: func(_ context.Context, request Request) LeaseResult {
		close(started)
		<-release
		return Failed(ErrUnavailable)
	}}
	a := New(Config{Now: func() time.Time { return now }, Gateways: []Gateway{g}})
	if err := a.SetDemand(testDemand(now)); err != nil {
		t.Fatal(err)
	}
	a.Reconcile(context.Background(), nil)
	now = now.Add(DefaultHeadStart)
	var res ReconcileResult
	done := make(chan struct{})
	go func() { defer close(done); res = a.Reconcile(context.Background(), nil) }()
	<-started
	a.RefreshUnavailable([]GatewayNetwork{testDemand(now).Endpoint.GatewayNetwork()})
	close(release)
	<-done
	if !res.FallbackPending || g.creates != 1 {
		t.Fatalf("inflight discovery wake did not yield with FallbackPending: res=%+v creates=%d", res, g.creates)
	}
	g.create = nil
	if a.Reconcile(context.Background(), nil).FallbackPending {
		t.Fatal("settled recovery pass left FallbackPending")
	}
	if g.creates != 2 || len(a.Facts()) != 1 {
		t.Fatal("inflight discovery wake lost")
	}
	a.Close(context.Background())
}

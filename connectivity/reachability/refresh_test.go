package reachability

import (
	"context"
	"testing"
	"time"
)

func TestDiscoveryRefreshIsOnlyForUnavailableDemand(t *testing.T) {
	now := time.Unix(1000, 0)
	available := false
	g := &fakeGateway{create: func(_ context.Context, request Request) LeaseResult {
		if !available {
			return Failed(ErrUnavailable)
		}
		return Granted(testLease(request))
	}}
	var refreshed []Endpoint
	a := New(Config{Now: func() time.Time { return now }, Gateways: []Gateway{g}, Observe: func(event Event) {
		if event.Kind == "gateway-catalog-changed" {
			refreshed = append(refreshed, event.Endpoint)
		}
	}})
	if err := a.SetDemand(testDemand(now)); err != nil {
		t.Fatal(err)
	}
	a.Reconcile(context.Background(), nil)
	now = now.Add(DefaultHeadStart)
	a.Reconcile(context.Background(), nil)
	a.Reconcile(context.Background(), nil)
	if g.creates != 1 {
		t.Fatal("unbounded gateway retry")
	}
	available = true
	e := testDemand(now).Endpoint
	a.RefreshUnavailable([]GatewayNetwork{
		NewGatewayNetwork(e.Generation+1, e.Egress, e.Local.Addr()),
		NewGatewayNetwork(e.Generation, "other", e.Local.Addr()),
	})
	a.Reconcile(t.Context(), nil)
	if g.creates != 1 {
		t.Fatal("unrelated generation or egress rewound discovery")
	}
	a.RefreshUnavailable([]GatewayNetwork{e.GatewayNetwork()})
	a.Reconcile(context.Background(), nil)
	if g.creates != 2 || len(a.Facts()) != 1 {
		t.Fatal("catalog change did not retry unavailable resource")
	}
	a.RefreshUnavailable([]GatewayNetwork{e.GatewayNetwork()})
	a.Reconcile(context.Background(), nil)
	if g.creates != 2 {
		t.Fatal("catalog change replaced held lease")
	}
	if len(refreshed) != 1 || refreshed[0] != e {
		t.Fatalf("unexpected catalog refreshes: %v", refreshed)
	}
	a.Close(context.Background())
}

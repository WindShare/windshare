package reachability

import (
	"context"
	"net/netip"
	"slices"
	"testing"
	"time"
)

func TestDiscoveryProgressKeepsDeferredGroupsAcrossCatalogChanges(t *testing.T) {
	first := netip.MustParseAddr("192.168.1.1")
	alias := first.Next()
	deferred := RouterGroup{alias.Next()}
	initial := RouterOffer{Source: ProvisionedRouters, Groups: []RouterGroup{{first, alias}, deferred}}
	var progress discoveryProgress
	progress.replace(initial, nil)
	progress.replace(RouterOffer{Source: ProvisionedRouters, Groups: []RouterGroup{{alias.Next().Next()}}}, []RouterGroup{deferred})
	returning := RouterOffer{Source: ProvisionedRouters, Groups: []RouterGroup{deferred, {alias, first}}}
	got := progress.replace(returning, nil)
	if len(got) != 1 || !slices.Equal(got[0], deferred) {
		t.Fatal("replayed aliases or consumed an untried server", got)
	}
}

func TestDiscoveryHistoryBoundAndReset(t *testing.T) {
	gateway := &gatewayCandidate{Gateway: &fakeGateway{}}
	plan := creationPlan{slots: []creationSlot{{candidate: gateway}}}
	slot := &plan.slots[0]
	first := netip.MustParseAddr("192.168.1.1")
	offer := func(ip netip.Addr) RouterOffer {
		return RouterOffer{Source: ProvisionedRouters, Groups: []RouterGroup{{ip}}}
	}
	ip := first
	for range DefaultCapacity {
		slot.admitGroups(offer(ip))
		if slot.pending.gateway == nil {
			t.Fatal("unused probe budget", ip)
		}
		plan.advance(gateway, nil)
		ip = ip.Next()
	}
	slot.admitGroups(offer(ip))
	slot.admitGroups(offer(first))
	if slot.pending.gateway != nil || len(slot.discovery.spent) != DefaultCapacity {
		t.Fatal("catalog churn exhausted history and reopened probes")
	}
	plan.reset()
	slot.admitGroups(offer(first))
	if !slices.Equal(slot.pending.groups[0], RouterGroup{first}) {
		t.Fatal("fresh creation cycle inherited spent probes")
	}
}

func TestGatewayCatalogOutlivesIndividualSocketGenerations(t *testing.T) {
	now := time.Unix(1000, 0)
	a := New(Config{Now: func() time.Time { return now }})
	defer a.Close(t.Context())
	available := false
	first := &fakeGateway{create: func(_ context.Context, req Request) LeaseResult {
		if !available {
			return Failed(ErrUnavailable)
		}
		return Granted(testLease(req))
	}}
	d := testDemand(now)
	a.SetGateways(d.Endpoint.Generation, []Gateway{first})
	catalog := d.Endpoint.GatewayNetwork()
	d.Endpoint.Generation++
	admit := func(d Demand) {
		t.Helper()
		if err := a.SetDemand(d); err != nil {
			t.Fatal(err)
		}
		a.Reconcile(t.Context(), nil)
		now = now.Add(DefaultHeadStart)
		a.Reconcile(t.Context(), nil)
	}
	admit(d)
	available = true
	a.RefreshUnavailable([]GatewayNetwork{d.Endpoint.GatewayNetwork()})
	a.Reconcile(t.Context(), nil)
	if first.creates != 1 {
		t.Fatal("socket generation accepted as a discovery update")
	}
	a.RefreshUnavailable([]GatewayNetwork{catalog})
	a.Reconcile(t.Context(), nil)
	if len(a.Facts()) != 1 {
		t.Fatal("fresh sockets could not use the shared discovery result")
	}
	next := &fakeGateway{}
	d.ID = "second/path"
	d.Endpoint.Generation++
	a.SetGateways(d.Endpoint.Generation, []Gateway{next})
	a.SetGateways(catalog.generation, []Gateway{first})
	admit(d)
	if len(a.Facts()) != 2 || next.creates != 1 || first.creates != 2 || first.deletes != 0 {
		t.Fatal("refresh must keep active mappings and update fresh requests")
	}
}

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

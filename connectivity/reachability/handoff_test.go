package reachability

import (
	"context"
	"net/netip"
	"testing"
	"time"
)

func TestUnconfirmedReleaseAcrossSocketGenerations(t *testing.T) {
	router := netip.MustParseAddr("192.168.1.1")
	for _, tc := range []struct {
		name    string
		replace bool
		change  retainedRouter
	}{
		{"surviving allocation", false, retainedRouter(router)},
		{"new authority", true, retainedRouter(router)},
		{"new attachment with same IP", true, retainedRouter{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Unix(100, 0)
			g := &routedGateway{router: router}
			cfg := Config{Now: func() time.Time { return now }, Gateways: []Gateway{g}, LeaseTTL: 24 * time.Second}
			a := New(cfg)
			d := testDemand(now)
			admitMapping(t, a, &now, d)
			expires := a.Facts()[0].ExpiresAt
			g.delete = func(context.Context, Request, Lease) error { return context.DeadlineExceeded }
			a.RetainBindings(func(Endpoint) bool { return false })
			a.Reconcile(t.Context(), nil)
			if tc.replace {
				a.RetireSockets(d.Endpoint.Generation, tc.change)
				next := a.Successor(cfg)
				a.Close(t.Context())
				a = next
			} else {
				a.RetainGateways(tc.change)
			}
			defer a.Close(t.Context())
			g.delete = nil
			d.Endpoint.Generation++
			if g.deletes != 1 || len(a.Facts()) != 0 {
				t.Fatal("retired lease was not drained")
			}
			admitMapping(t, a, &now, d)
			if tc.change == retainedRouter(router) {
				now = expires.Add(-time.Nanosecond)
				a.Reconcile(t.Context(), nil)
				if g.creates != 1 || len(a.Facts()) != 0 {
					t.Fatal("new socket generation replayed a possible live mapping")
				}
				now = expires
				a.Reconcile(t.Context(), nil)
			}
			if g.creates != 2 || len(a.Facts()) != 1 || a.Facts()[0].Endpoint != d.Endpoint {
				t.Fatal("new allocation did not obtain its own grant when eligible")
			}
		})
	}
}

func TestSuccessorDuringGatewayDelete(t *testing.T) {
	for _, tc := range []struct {
		name     string
		detached bool
		result   error
	}{
		{"continuous", false, context.DeadlineExceeded},
		{"confirmed deletion", false, nil},
		{"detached during cleanup", true, context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Unix(100, 0)
			g := &routedGateway{router: netip.MustParseAddr("192.168.1.1")}
			cfg := Config{Now: func() time.Time { return now }, Gateways: []Gateway{g}, LeaseTTL: 24 * time.Second}
			old := New(cfg)
			d := testDemand(now)
			admitMapping(t, old, &now, d)
			expires := old.Facts()[0].ExpiresAt
			old.RetireSockets(d.Endpoint.Generation, retainedRouter(g.router))
			next := old.Successor(cfg)
			defer next.Close(t.Context())
			d.Endpoint.Generation++
			sibling := d
			sibling.ID = "independent"
			sibling.Endpoint.Local = netip.AddrPortFrom(d.Endpoint.Local.Addr(), d.Endpoint.Local.Port()+1)
			if err := next.SetDemand(sibling); err != nil {
				t.Fatal(err)
			}
			admitMapping(t, next, &now, d)
			if facts := next.Facts(); g.creates != 2 || len(facts) != 1 || facts[0].Endpoint != sibling.Endpoint {
				t.Fatal("only the independent port should proceed while cleanup is queued", facts)
			}
			g.delete = func(context.Context, Request, Lease) error {
				// Reenter through the new owner before the original delete settles.
				next.Reconcile(t.Context(), nil)
				if g.creates != 2 {
					t.Error("successor wrote before the delete settled")
				}
				if tc.detached {
					next.RetainGateways(retainedRouter{})
					next.RetainGateways(retainedRouter(g.router))
				}
				return tc.result
			}
			old.Close(t.Context())
			g.delete = nil
			next.Reconcile(t.Context(), nil)
			if !tc.detached && tc.result != nil {
				if g.creates != 2 {
					t.Fatal("successor lost the delayed deletion failure")
				}
				now = expires
				next.Reconcile(t.Context(), nil)
			}
			if g.creates != 3 || len(next.Facts()) != 2 {
				t.Fatal("an expired or disconnected write blocked a new grant")
			}
		})
	}
}

func TestLateWriteFollowsOnlyItsRouterGroup(t *testing.T) {
	now := time.Unix(100, 0)
	primary := &routedGateway{router: netip.MustParseAddr("192.168.1.1")}
	alias := &routedGateway{router: primary.router.Next()}
	backup := &routedGateway{router: alias.router.Next()}
	cfg := Config{Now: func() time.Time { return now }, Gateways: []Gateway{primary}, LeaseTTL: 24 * time.Second}
	old := New(cfg)
	d := testDemand(now)
	var next *Authority
	primary.create = func(ctx context.Context, _ Request) LeaseResult {
		old.RetireSockets(d.Endpoint.Generation, retainedRouter(primary.router))
		cfg.Gateways = []Gateway{alias, primary, backup}
		next = old.Successor(cfg)
		result := UnresolvedWrite(MappingEvidence{}, ctx.Err())
		result.Router = RouterSelection{Server: netip.AddrPortFrom(primary.router, 5351), Group: RouterGroup{primary.router, alias.router}}
		return result
	}
	admitMapping(t, old, &now, d)
	old.Close(t.Context())
	defer next.Close(t.Context())
	primary.create = nil
	d.Endpoint.Generation++
	admitMapping(t, next, &now, d)
	if primary.creates != 1 || alias.creates != 0 || backup.creates != 1 || len(next.Facts()) != 1 {
		t.Fatal("a late unconfirmed write must defer the responder and its aliases only")
	}
}

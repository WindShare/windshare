package reachability

import (
	"context"
	"errors"
	"io"
	"net/netip"
	"slices"
	"testing"
	"time"
)

func TestUnconfirmedCreationDefersGatewayWrites(t *testing.T) {
	const lifetime = 10 * time.Second
	for _, tc := range []struct {
		name                        string
		cause                       error
		refreshDuring, refreshAfter bool
	}{
		{"lost last reply", io.ErrUnexpectedEOF, false, false},
		{"timeout", context.DeadlineExceeded, false, false},
		{"cancellation", context.Canceled, false, false},
		{"in-flight refresh", io.ErrUnexpectedEOF, true, false},
		{"later refresh", io.ErrUnexpectedEOF, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Unix(1000, 0)
			var a *Authority
			var failure Event
			first := &fakeGateway{create: func(context.Context, Request) LeaseResult {
				if tc.refreshDuring {
					a.RefreshUnavailable([]GatewayNetwork{testDemand(now).Endpoint.GatewayNetwork()})
				}
				return UnresolvedWrite(MappingEvidence{}, tc.cause)
			}}
			backup := &fakeGateway{}
			gateways := []Gateway{first}
			if tc.refreshDuring || tc.refreshAfter {
				// A catalog rewind must not authorize an unidentified alternative.
				gateways = append(gateways, backup)
			}
			a = New(Config{
				Now: func() time.Time { return now }, LeaseTTL: lifetime, Gateways: gateways,
				Observe: func(event Event) {
					if event.Kind == "lease-write-unconfirmed" {
						failure = event
					}
				},
			})
			defer a.Close(t.Context())
			d := testDemand(now)
			if err := a.SetDemand(d); err != nil {
				t.Fatal(err)
			}
			a.Reconcile(t.Context(), nil)
			now = now.Add(DefaultHeadStart)
			if a.Reconcile(t.Context(), nil).FallbackPending {
				t.Fatal("unconfirmed write requested immediate fallback")
			}
			if failure.CreationHold != lifetime || failure.RetryAfter != 0 || !errors.Is(failure.Error, tc.cause) || failure.Endpoint != d.Endpoint {
				t.Fatal("lost creation cause or mislabeled hold time", failure)
			}
			first.create = nil
			if tc.refreshAfter {
				a.RefreshUnavailable([]GatewayNetwork{testDemand(now).Endpoint.GatewayNetwork()})
			}
			now = now.Add(lifetime - time.Nanosecond)
			a.Reconcile(t.Context(), nil)
			if first.creates != 1 || backup.creates != 0 || len(a.Facts()) != 0 {
				t.Fatal("unconfirmed creation was replayed or published")
			}
			now = now.Add(time.Nanosecond)
			a.Reconcile(t.Context(), nil)
			if first.creates != 2 || backup.creates != 0 || len(a.Facts()) != 1 {
				t.Fatal("live demand did not recover after the requested term")
			}
		})
	}
}

type routedGateway struct {
	fakeGateway
	router netip.Addr
}

func (g *routedGateway) CreationRouter() netip.Addr { return g.router }

func TestCreationHoldSkipsOnlyConflictingRouters(t *testing.T) {
	const lifetime = 12 * time.Second
	now := time.Unix(1000, 0)
	primary := &routedGateway{router: netip.MustParseAddr("192.168.1.1")}
	primary.create = func(context.Context, Request) LeaseResult {
		return UnresolvedWrite(MappingEvidence{}, io.ErrUnexpectedEOF)
	}
	alias := &routedGateway{router: netip.MustParseAddr("::ffff:192.168.1.1")}
	other := &routedGateway{router: netip.MustParseAddr("192.168.1.254")}
	other.create = func(context.Context, Request) LeaseResult { return Failed(ErrUnavailable) }
	a := New(Config{Now: func() time.Time { return now }, Gateways: []Gateway{primary, alias, other}, LeaseTTL: lifetime})
	defer a.Close(t.Context())
	if err := a.SetDemand(testDemand(now)); err != nil {
		t.Fatal(err)
	}
	reconcile := func() bool { return a.Reconcile(t.Context(), nil).FallbackPending }
	reconcile()
	now = now.Add(DefaultHeadStart)
	if !reconcile() || other.creates != 0 {
		t.Fatal("expected one step and immediate independent fallback")
	}
	if reconcile() || alias.creates != 0 || other.creates != 1 {
		t.Fatal("wrong fallback")
	}
	a.RefreshUnavailable([]GatewayNetwork{testDemand(now).Endpoint.GatewayNetwork()})
	if reconcile() || primary.creates != 1 || alias.creates != 0 || other.creates != 2 {
		t.Fatal("refresh lost replay protection or independent fallback")
	}
	primary.create = nil
	now = now.Add(lifetime)
	if reconcile() || primary.creates != 2 || other.creates != 2 || len(a.Facts()) != 1 {
		t.Fatal("did not retry only the deferred candidate")
	}
}

func TestCreationHoldCapacityIsolatedByRoute(t *testing.T) {
	start := time.Unix(1000, 0)
	router := netip.MustParseAddr("192.168.1.1")
	other := netip.MustParseAddr("192.168.1.254")
	source := testDemand(start).Endpoint
	for _, tc := range []struct {
		name                    string
		held                    int
		change                  GatewayContinuity
		egress                  string
		wantPrimary, wantBackup int
	}{
		{"one slot left", DefaultCapacity - 1, nil, source.Egress, 1, 0},
		{"saturated route uses independent gateway", DefaultCapacity, nil, source.Egress, 0, 1},
		{"same IP on another interface", DefaultCapacity, nil, "8", 1, 0},
		{"same gateway after socket replacement", DefaultCapacity, retainedRouter(router), source.Egress, 0, 1},
		{"interface reused on another network", DefaultCapacity, retainedRouter{}, source.Egress, 1, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := start
			primary := &routedGateway{router: router}
			backup := &routedGateway{router: other}
			a := New(Config{Now: func() time.Time { return now }, Gateways: []Gateway{primary, backup}})
			defer a.Close(t.Context())

			// Withdrawn sockets leave evidence without consuming active demand slots.
			for i := 1; i <= tc.held; i++ {
				endpoint := source
				endpoint.Local = netip.AddrPortFrom(source.Local.Addr(), source.Local.Port()+uint16(i))
				a.holds.put(holdKey{resourceKey: resourceKey{endpoint: endpoint}}, RouterGroup{router}, creationHold{expires: now.Add(DefaultLeaseTTL)})
			}
			d := testDemand(now)
			d.Endpoint.Egress = tc.egress
			if tc.change != nil {
				a.RetireSockets(source.Generation, tc.change)
				d.Endpoint.Generation++
			}
			if err := a.SetDemand(d); err != nil {
				t.Fatal(err)
			}
			a.Reconcile(t.Context(), nil)
			now = now.Add(DefaultHeadStart)
			a.Reconcile(t.Context(), nil)
			if primary.creates != tc.wantPrimary || backup.creates != tc.wantBackup || len(a.Facts()) != 1 {
				t.Fatalf("primary writes %d, backup writes %d, facts %v", primary.creates, backup.creates, a.Facts())
			}
		})
	}
}

func TestCreationHoldOutlivesGraceWithoutOccupyingCapacity(t *testing.T) {
	const lifetime = 20 * time.Second
	now := time.Unix(1000, 0)
	g := &fakeGateway{create: func(context.Context, Request) LeaseResult {
		return UnresolvedWrite(MappingEvidence{}, io.ErrUnexpectedEOF)
	}}
	a := New(Config{Now: func() time.Time { return now }, Gateways: []Gateway{g}, Capacity: 1, LeaseTTL: lifetime})
	defer a.Close(t.Context())
	d := testDemand(now)
	activate := func(d Demand) {
		t.Helper()
		if err := a.SetDemand(d); err != nil {
			t.Fatal(err)
		}
		a.Reconcile(t.Context(), nil)
		now = now.Add(DefaultHeadStart)
		a.Reconcile(t.Context(), nil)
	}
	pause := func() {
		a.Withdraw(d.ID)
		a.Reconcile(t.Context(), nil)
		now = now.Add(DefaultGrace)
		a.Reconcile(t.Context(), nil)
	}
	activate(d)
	expires := now.Add(lifetime)
	g.create = nil
	pause()
	independent := d
	independent.Endpoint.Protocol = TCP
	activate(independent)
	if g.creates != 2 || len(a.Facts()) != 1 {
		t.Fatal("idle hold blocked a different protocol or consumed capacity")
	}
	pause()
	activate(d)
	a.RefreshUnavailable([]GatewayNetwork{testDemand(now).Endpoint.GatewayNetwork()})
	now = expires.Add(-time.Nanosecond)
	a.Reconcile(t.Context(), nil)
	if g.creates != 2 || len(a.Facts()) != 0 {
		t.Fatal("resume replayed the unconfirmed write")
	}
	now = expires
	a.Reconcile(t.Context(), nil)
	if g.creates != 3 || len(a.Facts()) != 1 {
		t.Fatal("resumed demand did not recover")
	}
}

type groupedGateway struct {
	fakeGateway
	groups []RouterGroup
	probed []netip.Addr
}

func (g *groupedGateway) CreationGroups(Request) ([]RouterGroup, error) {
	return g.groups, nil
}

func (g *groupedGateway) CreateOn(_ context.Context, req Request, batch RouterBatch) LeaseResult {
	for _, group := range batch.Groups {
		g.probed = append(g.probed, group[0])
		if group[0] == g.groups[1][0] {
			return Granted(testLease(req))
		}
	}
	return Failed(ErrUnavailable)
}

func TestDeferredGroupsResumeOnSeparateExpirations(t *testing.T) {
	now := time.Unix(1000, 0)
	first := netip.MustParseAddr("192.168.1.1")
	second := netip.MustParseAddr("192.168.1.2")
	g := &groupedGateway{groups: []RouterGroup{{first}, {second}}}
	var events []Event
	a := New(Config{
		Now: func() time.Time { return now }, Gateways: []Gateway{g},
		Observe: func(e Event) { events = append(events, e) },
	})
	defer a.Close(t.Context())
	d := testDemand(now)
	if err := a.SetDemand(d); err != nil {
		t.Fatal(err)
	}
	a.Reconcile(t.Context(), nil)
	now = now.Add(DefaultHeadStart)
	key := holdKey{resourceKey: resourceKey{endpoint: d.Endpoint, scope: d.Scope}}
	a.holds.put(key, RouterGroup{first}, creationHold{expires: now.Add(time.Second)})
	a.holds.put(key, RouterGroup{second}, creationHold{expires: now.Add(2 * time.Second)})
	step := func(want ...netip.Addr) {
		t.Helper()
		if a.Reconcile(t.Context(), nil).FallbackPending || g.creates != 0 || !slices.Equal(g.probed, want) {
			t.Fatalf("probes %v, unrestricted calls %d, want only %v", g.probed, g.creates, want)
		}
	}
	step()
	step()
	if len(events) != 1 || events[0].Kind != "lease-creation-deferred" || events[0].Error != nil {
		t.Fatal("deferral reported as failure or rescheduled during hold", events)
	}
	now = now.Add(time.Second)
	step(first)
	step(first)
	now = now.Add(time.Second)
	step(first, second)
	if len(a.Facts()) != 1 {
		t.Fatal("last deferred server did not supply a lease")
	}
}

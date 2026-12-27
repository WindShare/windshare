package reachability

import (
	"context"
	"errors"
	"net/netip"
	"sync"
	"testing"
	"time"
)

type fakeGateway struct {
	mu                       sync.Mutex
	delete                   func(context.Context, Request, Lease) error
	creates, renews, deletes int
	create                   func(context.Context, Request) LeaseResult
	renew                    func(context.Context, Request, Lease) LeaseResult
}

func (g *fakeGateway) Create(ctx context.Context, request Request) LeaseResult {
	g.mu.Lock()
	g.creates++
	g.mu.Unlock()
	if g.create != nil {
		return g.create(ctx, request)
	}
	return Granted(testLease(request))
}
func (g *fakeGateway) Renew(ctx context.Context, request Request, lease Lease) LeaseResult {
	g.mu.Lock()
	g.renews++
	g.mu.Unlock()
	if g.renew != nil {
		return g.renew(ctx, request, lease)
	}
	return Granted(testLease(request))
}
func (g *fakeGateway) Delete(ctx context.Context, request Request, lease Lease) error {
	g.mu.Lock()
	g.deletes++
	g.mu.Unlock()
	if g.delete != nil {
		return g.delete(ctx, request, lease)
	}
	return nil
}
func testLease(request Request) Lease {
	return Lease{External: netip.MustParseAddrPort("8.8.8.8:55000"), Lifetime: request.Lifetime, GatewayID: "router", ResourceID: "mapping", Kind: "ipv4-mapping"}
}
func testDemand(now time.Time) Demand {
	return Demand{ID: "session/path", Endpoint: Endpoint{Generation: 1, Egress: "7", Local: netip.MustParseAddrPort("192.168.1.5:4000"), Protocol: UDP}, Until: now.Add(time.Minute), Content: true}
}
func TestDemandLeaseLifecycle(t *testing.T) {
	now := time.Unix(1000, 0)
	gateway := &fakeGateway{}
	var events []Event
	a := New(Config{Now: func() time.Time { return now }, Gateways: []Gateway{gateway}, LeaseTTL: 20 * time.Second, Observe: func(e Event) { events = append(events, e) }})
	d := testDemand(now)
	if err := a.SetDemand(d); err != nil {
		t.Fatal(err)
	}
	a.Reconcile(context.Background(), nil)
	if gateway.creates != 0 {
		t.Fatal("ordinary ICE did not get head start")
	}
	now = now.Add(DefaultHeadStart)
	a.Reconcile(context.Background(), nil)
	if gateway.creates != 1 || len(a.Facts()) != 1 || a.Facts()[0].External.Port() != 55000 {
		t.Fatalf("missing actual tuple: %+v", a.Facts())
	}
	facts := a.Facts()
	facts[0].External = netip.AddrPort{}
	if !a.Facts()[0].External.IsValid() {
		t.Fatal("mutable facts")
	}
	now = now.Add(10 * time.Second)
	a.Reconcile(context.Background(), nil)
	if gateway.renews != 1 {
		t.Fatal("no renewal")
	}
	d.Direct = true
	d.RetainLease = true
	d.Until = now.Add(time.Minute)
	if err := a.SetDemand(d); err != nil {
		t.Fatal(err)
	}
	now = now.Add(10 * time.Second)
	a.Reconcile(context.Background(), nil)
	if gateway.renews != 2 {
		t.Fatal("admitted lane lost lease")
	}
	a.Withdraw(d.ID)
	a.Reconcile(context.Background(), nil)
	if len(a.Facts()) != 0 || gateway.deletes != 0 {
		t.Fatal("grace/publication")
	}
	now = now.Add(DefaultGrace)
	a.Reconcile(context.Background(), nil)
	if gateway.deletes != 1 {
		t.Fatal("lease not revoked")
	}
	if len(events) != 4 {
		t.Fatalf("events %d", len(events))
	}
	a.Close(context.Background())
	if !errors.Is(a.SetDemand(testDemand(now)), ErrClosed) {
		t.Fatal("closed authority accepted demand")
	}
}
func TestEquivalentDemandsAndDistinctScopes(t *testing.T) {
	now := time.Unix(1000, 0)
	g := &fakeGateway{}
	a := New(Config{Now: func() time.Time { return now }, Gateways: []Gateway{g}})
	first := testDemand(now)
	second := first
	second.ID = "other/session"
	for _, d := range []Demand{first, second} {
		if err := a.SetDemand(d); err != nil {
			t.Fatal(err)
		}
	}
	a.Reconcile(context.Background(), nil)
	now = now.Add(DefaultHeadStart)
	a.Reconcile(context.Background(), nil)
	if g.creates != 1 {
		t.Fatal("equivalent demands duplicated mapping")
	}
	a.Withdraw(first.ID)
	a.Reconcile(context.Background(), nil)
	if g.deletes != 0 || len(a.Facts()) != 1 {
		t.Fatal("other path lost retained mapping")
	}
	third := second
	third.ID = "restricted"
	third.Scope.Remote = netip.MustParseAddrPort("1.1.1.1:4000")
	if err := a.SetDemand(third); err != nil {
		t.Fatal(err)
	}
	a.Reconcile(context.Background(), nil)
	now = now.Add(DefaultHeadStart)
	a.Reconcile(context.Background(), nil)
	if g.creates != 2 || len(a.Facts()) != 2 {
		t.Fatal("restricted scope incorrectly merged")
	}
	if eligible := a.MappingsForSelection([]Endpoint{first.Endpoint}); len(eligible) != 1 || eligible[0].Scope.Remote.IsValid() {
		t.Fatal("a restricted lease was offered to an unrelated pair", eligible)
	}
	a.Retire(1)
	if len(a.MappingsForSelection([]Endpoint{first.Endpoint})) != 0 {
		t.Fatal("retired generation remained selectable until cleanup")
	}
	a.Reconcile(context.Background(), nil)
	if g.deletes != 2 || len(a.Facts()) != 0 {
		t.Fatal("retired generation retained facts")
	}
	if err := a.SetDemand(second); !errors.Is(err, ErrInvalid) {
		t.Fatal("retired generation accepted demand")
	}
}
func TestInvalidLeaseFallbackAndDemandLimits(t *testing.T) {
	now := time.Unix(1000, 0)
	bad := &fakeGateway{create: func(_ context.Context, r Request) LeaseResult {
		lease := testLease(r)
		lease.External = netip.MustParseAddrPort("100.64.0.1:5000")
		return Granted(lease)
	}}
	good := &fakeGateway{}
	a := New(Config{Now: func() time.Time { return now }, Gateways: []Gateway{bad, good}, Capacity: 1})
	d := testDemand(now)
	d.Until = now.Add(time.Hour)
	if err := a.SetDemand(d); err != nil {
		t.Fatal(err)
	}
	other := d
	other.ID = "other"
	if err := a.SetDemand(other); !errors.Is(err, ErrCapacity) {
		t.Fatal("capacity")
	}
	badDemand := d
	badDemand.Content = false
	if err := a.SetDemand(badDemand); !errors.Is(err, ErrInvalid) {
		t.Fatal("browse mapping")
	}
	a.Reconcile(context.Background(), nil)
	now = now.Add(DefaultHeadStart)
	if a.Reconcile(context.Background(), nil).FallbackPending || bad.deletes != 1 || good.creates != 1 {
		t.Fatal("invalid lease was not cleaned up and replaced in this pass")
	}
	a.Reconcile(context.Background(), nil)
	if good.creates != 1 {
		t.Fatal("settled resource retried")
	}
	now = now.Add(time.Minute)
	a.Reconcile(context.Background(), nil)
	now = now.Add(DefaultGrace)
	a.Reconcile(context.Background(), nil)
	if good.deletes != 1 {
		t.Fatal("unbounded demand TTL")
	}
}
func TestLateCompletionAfterWithdrawRevoked(t *testing.T) {
	now := time.Unix(1000, 0)
	started := make(chan struct{})
	release := make(chan struct{})
	g := &fakeGateway{create: func(ctx context.Context, r Request) LeaseResult {
		close(started)
		<-release
		return Granted(testLease(r))
	}}
	a := New(Config{Now: func() time.Time { return now }, Gateways: []Gateway{g}})
	if err := a.SetDemand(testDemand(now)); err != nil {
		t.Fatal(err)
	}
	a.Reconcile(context.Background(), nil)
	now = now.Add(DefaultHeadStart)
	done := make(chan struct{})
	go func() { defer close(done); a.Reconcile(context.Background(), nil) }()
	<-started
	a.Withdraw("session/path")
	close(release)
	<-done
	if g.deletes != 1 || len(a.Facts()) != 0 {
		t.Fatal("late mapping leaked")
	}
}

func TestRetiredBindingRejectsLateGrantOnIdenticalPort(t *testing.T) {
	now := time.Unix(1000, 0)
	d := testDemand(now)
	old, fresh := &fakeGateway{}, &fakeGateway{}
	a := New(Config{Now: func() time.Time { return now }, Gateways: []Gateway{old}})
	defer a.Close(t.Context())
	admit := func() {
		t.Helper()
		if err := a.SetDemand(d); err != nil {
			t.Error(err)
		}
	}
	old.create = func(ctx context.Context, req Request) LeaseResult {
		// The reply races a catalog replacement and the same demand ID
		// returning on a newly bound socket with an identical endpoint.
		a.RetainBindings(func(Endpoint) bool { return false })
		if ctx.Err() == nil {
			t.Error("retirement failed to cancel gateway work")
		}
		a.SetGateways(2, []Gateway{fresh})
		admit()
		return Granted(testLease(req))
	}
	admit()
	a.Reconcile(t.Context(), nil)
	now = now.Add(DefaultHeadStart)
	a.Reconcile(t.Context(), func(Fact) { t.Error("old grant announced for new binding") })
	if old.deletes != 1 || len(a.Facts()) != 0 {
		t.Fatal("old lease was not drained before reuse")
	}
	a.Reconcile(t.Context(), nil)
	now = now.Add(DefaultHeadStart)
	a.Reconcile(t.Context(), nil)
	if fresh.creates != 1 || len(a.Facts()) != 1 || fresh.deletes != 0 {
		t.Fatal("fresh grant not independently owned")
	}
	a.Withdraw(d.ID)
	admit()
	if len(a.Facts()) != 1 {
		t.Fatal("temporary withdrawal lost the live mapping")
	}
	a.Withdraw(d.ID)
	a.RetainBindings(func(Endpoint) bool { return false })
	admit()
	if len(a.Facts()) != 0 || len(a.MappingsForSelection([]Endpoint{d.Endpoint})) != 0 {
		t.Fatal("retiring an idle binding allowed resurrection during grace")
	}
	a.Reconcile(t.Context(), nil)
	if fresh.deletes != 1 {
		t.Fatal("retirement should bypass the idle grace period")
	}
}
func TestRenewFailureExpiryAndIPv6(t *testing.T) {
	now := time.Unix(1000, 0)
	g := &fakeGateway{renew: func(context.Context, Request, Lease) LeaseResult { return Failed(ErrUnavailable) }}
	a := New(Config{Now: func() time.Time { return now }, Gateways: []Gateway{g}, LeaseTTL: 10 * time.Second})
	d := testDemand(now)
	d.Endpoint.Local = netip.MustParseAddrPort("[2606:4700::1]:4000")
	if err := a.SetDemand(d); err != nil {
		t.Fatal(err)
	}
	a.Reconcile(context.Background(), nil)
	if len(a.Facts()) != 1 {
		t.Fatal("native IPv6 missing")
	}
	now = now.Add(DefaultHeadStart)
	a.Reconcile(context.Background(), nil)
	now = now.Add(10 * time.Second)
	a.Reconcile(context.Background(), nil)
	if len(a.Facts()) != 1 {
		t.Fatal("expired mapping retained")
	}
	a.Close(context.Background())
}
func TestPublicAddress(t *testing.T) {
	for _, s := range []string{"8.8.8.8", "1.1.1.1", "2606:4700::1", "2001:4860::1"} {
		if !PublicAddress(netip.MustParseAddr(s)) {
			t.Fatal(s)
		}
	}
	for _, s := range []string{"0.0.0.0", "127.0.0.1", "192.168.1.1", "100.64.1.2", "192.0.2.1", "198.51.100.1", "203.0.113.1", "240.1.2.3", "fe80::1", "fc00::1", "2001:db8::1", "2002::1", "3fff::1", "::1"} {
		if PublicAddress(netip.MustParseAddr(s)) {
			t.Fatal(s)
		}
	}
}
func TestConcurrentReconcileCreatesOnce(t *testing.T) {
	now := time.Unix(1000, 0)
	g := &fakeGateway{}
	a := New(Config{Now: func() time.Time { return now }, Gateways: []Gateway{g}})
	if err := a.SetDemand(testDemand(now)); err != nil {
		t.Fatal(err)
	}
	a.Reconcile(context.Background(), nil)
	now = now.Add(DefaultHeadStart)
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() { a.Reconcile(context.Background(), nil) })
	}
	wg.Wait()
	if g.creates != 1 {
		t.Fatal("parallel duplicate mapping")
	}
	a.Close(context.Background())
}
func TestDefaultCapacityFitsDualProtocolMultiPathDemands(t *testing.T) {
	now := time.Unix(1000, 0)
	a := New(Config{Now: func() time.Time { return now }})
	defer a.Close(context.Background())
	for i := range DefaultCapacity {
		d := testDemand(now)
		d.ID = "demand/" + string(rune('a'+i/26)) + string(rune('a'+i%26))
		if i%2 == 1 {
			d.Endpoint.Protocol = TCP
		}
		d.Endpoint.Local = netip.AddrPortFrom(netip.MustParseAddr("192.168.1.5"), uint16(4000+i))
		if err := a.SetDemand(d); err != nil {
			t.Fatalf("demand %d rejected under DefaultCapacity=%d: %v", i, DefaultCapacity, err)
		}
	}
	overflow := testDemand(now)
	overflow.ID = "demand/overflow"
	if err := a.SetDemand(overflow); !errors.Is(err, ErrCapacity) {
		t.Fatalf("demand past DefaultCapacity=%d accepted: %v", DefaultCapacity, err)
	}
}

func TestReconcileReportsLeaseReadyFactsIncrementally(t *testing.T) {
	now := time.Unix(1000, 0)
	var mu sync.Mutex
	port := uint16(55000)
	releaseTCP := make(chan struct{})
	g := &fakeGateway{
		create: func(ctx context.Context, r Request) LeaseResult {
			if r.Endpoint.Protocol == TCP {
				select {
				case <-ctx.Done():
					return Failed(ctx.Err())
				case <-releaseTCP:
				}
			}
			mu.Lock()
			p := port
			port++
			mu.Unlock()
			return Granted(Lease{
				External:   netip.AddrPortFrom(netip.MustParseAddr("8.8.8.8"), p),
				Lifetime:   r.Lifetime,
				GatewayID:  "router",
				ResourceID: "mapping",
				Kind:       "ipv4-mapping",
			})
		},
		renew: func(_ context.Context, r Request, current Lease) LeaseResult {
			return Granted(current)
		},
	}
	a := New(Config{Now: func() time.Time { return now }, Gateways: []Gateway{g}, LeaseTTL: 20 * time.Second})
	defer a.Close(context.Background())
	udp := testDemand(now)
	tcp := udp
	tcp.ID = "session/path/tcp"
	tcp.Endpoint.Protocol = TCP
	if err := a.SetDemand(udp); err != nil {
		t.Fatal(err)
	}
	if err := a.SetDemand(tcp); err != nil {
		t.Fatal(err)
	}
	a.Reconcile(context.Background(), nil)
	now = now.Add(DefaultHeadStart)
	ready := make(chan Fact, 4)
	done := make(chan struct{})
	go func() {
		defer close(done)
		a.Reconcile(context.Background(), func(f Fact) { ready <- f })
	}()
	select {
	case got := <-ready:
		if got.Endpoint.Protocol != UDP || got.External != netip.MustParseAddrPort("8.8.8.8:55000") || got.GatewayID != "router" {
			t.Fatalf("unexpected early lease fact: %+v", got)
		}
	case <-done:
		t.Fatal("UDP fact waited for blocked TCP sibling")
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for UDP lease fact")
	}
	close(releaseTCP)
	<-done
	select {
	case got := <-ready:
		if got.Endpoint.Protocol != TCP || got.External != netip.MustParseAddrPort("8.8.8.8:55001") {
			t.Fatalf("unexpected TCP lease fact: %+v", got)
		}
	default:
		t.Fatal("missing TCP lease fact")
	}
	// Unchanged renewal must not re-fire onLeaseReady.
	now = now.Add(10 * time.Second)
	a.Reconcile(context.Background(), func(f Fact) { ready <- f })
	select {
	case got := <-ready:
		t.Fatalf("unchanged renewal reported duplicate lease fact: %+v", got)
	default:
	}
}

func TestWithdrawStartsGraceWindowImmediately(t *testing.T) {
	t.Run("single reconcile after grace revokes without pre-grace pass", func(t *testing.T) {
		now := time.Unix(1000, 0)
		g := &fakeGateway{}
		a := New(Config{Now: func() time.Time { return now }, Gateways: []Gateway{g}})
		defer a.Close(t.Context())

		d := testDemand(now)
		if err := a.SetDemand(d); err != nil {
			t.Fatal(err)
		}
		a.Reconcile(t.Context(), nil)
		now = now.Add(DefaultHeadStart)
		a.Reconcile(t.Context(), nil)
		if g.creates != 1 || len(a.Facts()) != 1 {
			t.Fatalf("expected active lease before withdraw: creates=%d facts=%v", g.creates, a.Facts())
		}

		a.Withdraw(d.ID)
		now = now.Add(DefaultGrace - time.Nanosecond)
		if len(a.Facts()) != 0 || len(a.MappingsForSelection([]Endpoint{d.Endpoint})) != 1 {
			t.Fatal("a live idle lease must be selectable without publication")
		}
		a.Reconcile(t.Context(), nil)
		if g.deletes != 0 {
			t.Fatalf("lease revoked before grace elapsed: deletes=%d", g.deletes)
		}

		now = now.Add(time.Nanosecond)
		if len(a.MappingsForSelection([]Endpoint{d.Endpoint})) != 0 {
			t.Fatal("selection outlived the grace deadline")
		}
		a.Reconcile(t.Context(), nil)
		if g.deletes != 1 {
			t.Fatalf("lease not revoked at grace deadline: deletes=%d", g.deletes)
		}
	})

	t.Run("resumed demand resets grace window without intervening reconcile", func(t *testing.T) {
		now := time.Unix(1000, 0)
		g := &fakeGateway{}
		a := New(Config{Now: func() time.Time { return now }, Gateways: []Gateway{g}})
		defer a.Close(t.Context())

		d := testDemand(now)
		if err := a.SetDemand(d); err != nil {
			t.Fatal(err)
		}
		a.Reconcile(t.Context(), nil)
		now = now.Add(DefaultHeadStart)
		a.Reconcile(t.Context(), nil)

		a.Withdraw(d.ID)
		now = now.Add(DefaultGrace - time.Second)
		d.Until = now.Add(time.Minute)
		if err := a.SetDemand(d); err != nil {
			t.Fatal(err)
		}
		// Second withdrawal must start a fresh full grace period rather than
		// inheriting the stale deadline from the first withdrawal.
		a.Withdraw(d.ID)
		now = now.Add(DefaultGrace - time.Nanosecond)
		a.Reconcile(t.Context(), nil)
		if g.deletes != 0 {
			t.Fatalf("lease revoked using stale grace deadline: deletes=%d", g.deletes)
		}

		now = now.Add(time.Nanosecond)
		a.Reconcile(t.Context(), nil)
		if g.deletes != 1 {
			t.Fatalf("lease not revoked at refreshed grace deadline: deletes=%d", g.deletes)
		}
	})

	t.Run("unretained direct admission starts grace window immediately", func(t *testing.T) {
		now := time.Unix(1000, 0)
		g := &fakeGateway{}
		a := New(Config{Now: func() time.Time { return now }, Gateways: []Gateway{g}})
		defer a.Close(t.Context())

		d := testDemand(now)
		if err := a.SetDemand(d); err != nil {
			t.Fatal(err)
		}
		a.Reconcile(t.Context(), nil)
		now = now.Add(DefaultHeadStart)
		a.Reconcile(t.Context(), nil)

		d.Direct = true
		d.RetainLease = false
		d.Until = now.Add(time.Minute)
		if err := a.SetDemand(d); err != nil {
			t.Fatal(err)
		}
		now = now.Add(DefaultGrace)
		a.Reconcile(t.Context(), nil)
		if g.deletes != 1 {
			t.Fatalf("unretained direct lease not revoked at grace deadline: deletes=%d", g.deletes)
		}
	})
}

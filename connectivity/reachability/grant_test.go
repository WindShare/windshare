package reachability

import (
	"context"
	"net/netip"
	"testing"
	"time"
)

func (retainedRouter) PreservesSourceGateways(netip.Addr) bool { return false }

func (router retainedRouter) PreservesMappingRoute(ip netip.Addr, index int, gateway netip.Addr) bool {
	return ip == testDemand(time.Time{}).Endpoint.Local.Addr() && index == 7 && router.PreservesGateway(index, gateway)
}

func TestMappingRecoveryAfterBackupWithdrawal(t *testing.T) {
	const lifetime = 8 * time.Second
	now := time.Unix(100, 0)
	owner := &routedGateway{router: netip.MustParseAddr("192.168.1.1")}
	backup := &routedGateway{router: netip.MustParseAddr("192.168.1.254")}
	a := New(Config{Now: func() time.Time { return now }, Gateways: []Gateway{owner, backup}, LeaseTTL: lifetime})
	defer a.Close(t.Context())
	if err := a.SetDemand(testDemand(now)); err != nil {
		t.Fatal(err)
	}
	a.Reconcile(t.Context(), nil)
	now = now.Add(DefaultHeadStart)
	a.Reconcile(t.Context(), nil)
	first := a.Facts()[0].MappingBinding
	change := retainedRouter(owner.router)
	if !a.RetainMappingRoutes(change).Preserves(first) {
		t.Fatal("lost the original grant")
	}
	// The original router is temporarily excluded at expiry. Only a
	// surviving fallback may use that window before reinstallation.
	now = now.Add(lifetime)
	a.Reconcile(t.Context(), nil)
	if backup.creates != 0 || len(a.Facts()) != 0 {
		t.Fatal("a withdrawn fallback received a new request")
	}
	now = now.Add(DefaultOperationTimeout)
	a.Reconcile(t.Context(), nil)
	if owner.creates != 2 || len(a.Facts()) != 1 {
		t.Fatal("missing reinstalled grant")
	}
	next := a.Facts()[0].MappingBinding
	kept := a.RetainMappingRoutes(change)
	if kept.Preserves(first) || !kept.Preserves(next) {
		t.Fatal("same tuple and server identifiers resurrected an expired grant")
	}
}

func TestGrantDeadlineAndIndependentFallback(t *testing.T) {
	const lifetime = time.Second
	for _, tc := range []struct {
		name    string
		elapsed time.Duration
		live    bool
	}{
		{"still usable", lifetime - time.Nanosecond, true},
		{"at expiry", lifetime, false},
		{"past expiry", lifetime + time.Millisecond, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Unix(100, 0)
			first := &routedGateway{router: netip.MustParseAddr("192.168.1.1")}
			first.create = func(context.Context, Request) LeaseResult { return Failed(ErrUnavailable) }
			primary := &routedGateway{router: netip.MustParseAddr("192.168.1.2")}
			alias := &routedGateway{router: netip.MustParseAddr("192.168.1.3")}
			backup := &routedGateway{router: netip.MustParseAddr("192.168.1.254")}
			primary.create = func(_ context.Context, req Request) LeaseResult {
				now = now.Add(tc.elapsed)
				lease := testLease(req)
				lease.Lifetime = lifetime
				result := Granted(lease)
				result.Router = RouterSelection{Server: netip.AddrPortFrom(primary.router, 5351), Group: RouterGroup{primary.router, alias.router}}
				return result
			}
			a := New(Config{Now: func() time.Time { return now }, Gateways: []Gateway{first, primary, alias, backup}})
			defer a.Close(t.Context())
			if err := a.SetDemand(testDemand(now)); err != nil {
				t.Fatal(err)
			}
			var announced []Fact
			step := func() bool {
				return a.Reconcile(t.Context(), func(f Fact) { announced = append(announced, f) }).FallbackPending
			}
			step()
			now = now.Add(DefaultHeadStart)
			expires := now.Add(lifetime)
			pending := step()
			if first.creates != 1 || primary.creates != 1 {
				t.Fatal("quick rejection did not advance to the next gateway")
			}
			if tc.live {
				if pending || len(announced) != 1 || announced[0].ExpiresAt != expires || backup.creates != 0 {
					t.Fatal("usable grant did not keep its original deadline", pending, announced)
				}
				return
			}
			if !pending || len(announced) != 0 || len(a.Facts()) != 0 {
				t.Fatal("expired grant displaced fallback", pending, announced, a.Facts())
			}
			if step() || first.creates != 1 || primary.creates != 1 || primary.deletes != 0 || alias.creates != 0 || backup.creates != 1 || len(announced) != 1 {
				t.Fatal("expected only independent fallback", first.creates, primary.creates, primary.deletes, alias.creates, backup.creates, announced)
			}
		})
	}
}

func TestExpiredGrantRecoveryBudget(t *testing.T) {
	const (
		lifetime = time.Second
		leaseTTL = 8 * time.Second
	)
	for _, mode := range []string{"creation", "renewal"} {
		t.Run(mode, func(t *testing.T) {
			now := time.Unix(100, 0)
			g := &routedGateway{router: netip.MustParseAddr("192.168.1.1")}
			expired := func(req Request) LeaseResult {
				now = now.Add(lifetime)
				lease := testLease(req)
				lease.Lifetime = lifetime
				lease.Renewal = ReapplyMapping
				return Granted(lease)
			}
			g.create = func(_ context.Context, req Request) LeaseResult {
				if mode == "creation" {
					return expired(req)
				}
				return Granted(testLease(req))
			}
			g.renew = func(_ context.Context, req Request, _ Lease) LeaseResult { return expired(req) }
			var exhausted []Event
			a := New(Config{Now: func() time.Time { return now }, Gateways: []Gateway{g}, LeaseTTL: leaseTTL, Observe: func(e Event) {
				if e.Kind == recoveryExhaustedEvent {
					exhausted = append(exhausted, e)
				}
			}})
			defer a.Close(t.Context())
			step := func(delta time.Duration) {
				t.Helper()
				now = now.Add(delta)
				if err := a.SetDemand(testDemand(now)); err != nil {
					t.Fatal(err)
				}
				a.Reconcile(t.Context(), nil)
			}
			step(0)
			step(DefaultHeadStart)
			for attempt := 1; attempt <= 1+maxMappingRetries; attempt++ {
				if mode == "renewal" {
					step(leaseTTL / 2)
					if g.renews != attempt {
						t.Fatal("missing renewal", attempt, g.renews)
					}
				}
				a.RefreshUnavailable([]GatewayNetwork{testDemand(now).Endpoint.GatewayNetwork()})
				step(lifetime - time.Nanosecond)
				if g.creates != attempt || g.deletes != 0 || len(a.Facts()) != 0 {
					t.Fatal("unexpected state during exclusion", attempt, g.creates, g.deletes, a.Facts())
				}
				// The first retry is eligible as soon as the write expires.
				// Later creation failures also have a backoff.
				step(time.Nanosecond)
				if mode == "creation" && attempt > 1 && attempt <= maxMappingRetries {
					if g.creates != attempt {
						t.Fatal("creation backoff skipped", attempt)
					}
					step(DefaultDemandTTL - lifetime)
				}
			}
			step(DefaultDemandTTL - lifetime)
			if g.creates != 1+maxMappingRetries || len(exhausted) != 1 || exhausted[0].CreationHold != lifetime || len(a.Facts()) != 0 {
				t.Fatal("expired grants bypassed recovery budget", g.creates, exhausted, a.Facts())
			}
		})
	}
}

func TestExpiredGrantAfterWithdrawalRetainsOnlyWriteEvidence(t *testing.T) {
	const lifetime = time.Second
	const headStart = lifetime / 4
	now := time.Unix(100, 0)
	d := testDemand(now)
	primary := &routedGateway{router: netip.MustParseAddr("192.168.1.1")}
	backup := &routedGateway{router: netip.MustParseAddr("192.168.1.254")}
	a := New(Config{Now: func() time.Time { return now }, Gateways: []Gateway{primary, backup}, HeadStart: headStart})
	defer a.Close(t.Context())
	primary.create = func(_ context.Context, req Request) LeaseResult {
		a.Withdraw(d.ID)
		now = now.Add(lifetime)
		lease := testLease(req)
		lease.Lifetime = lifetime
		return Granted(lease)
	}
	start := func() bool {
		t.Helper()
		if err := a.SetDemand(d); err != nil {
			t.Fatal(err)
		}
		a.Reconcile(t.Context(), nil)
		now = now.Add(headStart)
		return a.Reconcile(t.Context(), nil).FallbackPending
	}
	if start() || primary.deletes != 0 || backup.creates != 0 || len(a.Facts()) != 0 {
		t.Fatal("withdrawn demand triggered cleanup or fallback", primary.deletes, backup.creates, a.Facts())
	}
	// A new demand can use an independent router before the last write expires.
	d.ID = "resumed"
	if start() || primary.creates != 1 || backup.creates != 1 || len(a.Facts()) != 1 {
		t.Fatal("resumed demand did not respect the last write", primary.creates, backup.creates, a.Facts())
	}
}

package reachability

import (
	"context"
	"errors"
	"net/netip"
	"testing"
	"time"
)

func TestReleaseUsesRemainingMappingLifetime(t *testing.T) {
	const lifetime = 24 * time.Second
	const halfway = lifetime / 2
	for _, tc := range []struct {
		name      string
		renew     func(context.Context, Request, Lease) LeaseResult
		wantUntil time.Duration
	}{
		{"initial grant", nil, lifetime},
		{"confirmed renewal", func(_ context.Context, req Request, _ Lease) LeaseResult {
			return Granted(testLease(req))
		}, halfway + lifetime},
		{"unconfirmed extension", func(context.Context, Request, Lease) LeaseResult {
			return UnconfirmedRenewal(ErrInvalidResponse, RetryWithBackoff)
		}, halfway + lifetime},
		{"shorter evidence cannot truncate grant", func(context.Context, Request, Lease) LeaseResult {
			return LeaseResult{Status: LeaseUnchanged, Retry: RetryWithBackoff, Outstanding: &MappingEvidence{Source: FailedMappingRollback, Lifetime: time.Second}}
		}, lifetime},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Unix(100, 0)
			g := &routedGateway{router: netip.MustParseAddr("192.168.1.1")}
			const responseDelay = 500 * time.Millisecond
			g.create = func(_ context.Context, req Request) LeaseResult {
				now = now.Add(responseDelay)
				return Granted(testLease(req))
			}
			g.renew = tc.renew
			g.delete = func(context.Context, Request, Lease) error {
				now = now.Add(time.Second)
				return context.DeadlineExceeded
			}
			var release Event
			a := New(Config{
				Now: func() time.Time { return now }, Gateways: []Gateway{g}, LeaseTTL: lifetime,
				Observe: func(e Event) {
					if errors.Is(e.Error, context.DeadlineExceeded) {
						release = e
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
			a.Reconcile(t.Context(), nil)
			issued := now.Add(-responseDelay)
			if facts := a.Facts(); len(facts) != 1 || !facts[0].ExpiresAt.Equal(issued.Add(lifetime)) {
				t.Fatal("response latency extended publication", facts)
			}
			expires := now.Add(tc.wantUntil)
			if tc.renew != nil {
				now = now.Add(halfway)
				a.Reconcile(t.Context(), nil)
			}
			a.Withdraw(d.ID)
			a.Reconcile(t.Context(), nil)
			now = now.Add(DefaultGrace)
			a.Reconcile(t.Context(), nil)
			if g.deletes != 1 || len(a.Facts()) != 0 {
				t.Fatal("release must retire the lease after one deletion")
			}
			d.ID = "resumed"
			if err := a.SetDemand(d); err != nil {
				t.Fatal(err)
			}
			a.Reconcile(t.Context(), nil)
			wantHold := expires.Sub(now)
			now = now.Add(DefaultHeadStart)
			a.Reconcile(t.Context(), nil)
			now = expires.Add(-time.Nanosecond)
			a.Reconcile(t.Context(), nil)
			if g.creates != 1 || g.deletes != 1 || len(a.Facts()) != 0 {
				t.Fatalf("replayed or republished before expiry: creates=%d deletes=%d facts=%v", g.creates, g.deletes, a.Facts())
			}
			now = expires
			a.Reconcile(t.Context(), nil)
			if g.creates != 2 || len(a.Facts()) != 1 {
				t.Fatal("ongoing demand did not recover at the original deadline")
			}
			if release.Kind != "lease-revocation-unconfirmed" || release.CreationHold != wantHold {
				t.Fatalf("release=%+v, want remaining hold %v", release, wantHold)
			}
		})
	}
}

func TestInvalidGrantRollbackPreservesReportedLifetime(t *testing.T) {
	const lifetime = 16 * time.Second
	now := time.Unix(100, 0)
	g := &routedGateway{router: netip.MustParseAddr("192.168.1.1")}
	g.create = func(_ context.Context, req Request) LeaseResult {
		lease := testLease(req)
		lease.Lifetime = lifetime
		return Granted(lease)
	}
	g.delete = func(context.Context, Request, Lease) error { return context.DeadlineExceeded }
	a := New(Config{Now: func() time.Time { return now }, Gateways: []Gateway{g}, LeaseTTL: lifetime / 2})
	defer a.Close(t.Context())
	if err := a.SetDemand(testDemand(now)); err != nil {
		t.Fatal(err)
	}
	a.Reconcile(t.Context(), nil)
	now = now.Add(DefaultHeadStart)
	a.Reconcile(t.Context(), nil)
	g.create = nil
	a.RefreshUnavailable([]GatewayNetwork{testDemand(now).Endpoint.GatewayNetwork()})
	now = now.Add(lifetime - time.Nanosecond)
	a.Reconcile(t.Context(), nil)
	if g.creates != 1 || g.deletes != 1 || len(a.Facts()) != 0 {
		t.Fatal("failed rollback lost the overlong grant")
	}
	now = now.Add(time.Nanosecond)
	a.Reconcile(t.Context(), nil)
	if g.creates != 2 || len(a.Facts()) != 1 {
		t.Fatal("invalid grant prevented recovery after expiry")
	}
}

func TestLateGrantReleasePinsOnlyOriginalRouterGroup(t *testing.T) {
	now := time.Unix(100, 0)
	d := testDemand(now)
	primary := &routedGateway{router: netip.MustParseAddr("192.168.1.1")}
	alias := &routedGateway{router: netip.MustParseAddr("192.168.1.2")}
	other := &routedGateway{router: netip.MustParseAddr("192.168.1.3")}
	a := New(Config{Now: func() time.Time { return now }, Gateways: []Gateway{primary, alias, other}, Capacity: 1})
	defer a.Close(t.Context())
	primary.create = func(_ context.Context, req Request) LeaseResult {
		a.Withdraw(d.ID)
		result := Granted(testLease(req))
		result.Router = RouterSelection{Server: netip.AddrPortFrom(primary.router, 5351), Group: RouterGroup{primary.router, alias.router}}
		return result
	}
	primary.delete = func(context.Context, Request, Lease) error { return context.DeadlineExceeded }
	activate := func() {
		t.Helper()
		if err := a.SetDemand(d); err != nil {
			t.Fatal(err)
		}
		a.Reconcile(t.Context(), nil)
		now = now.Add(DefaultHeadStart)
		a.Reconcile(t.Context(), nil)
	}
	activate()
	if primary.deletes != 1 || len(a.Facts()) != 0 {
		t.Fatal("late grant was not revoked")
	}
	primary.create = nil
	activate()
	if primary.creates != 1 || alias.creates != 0 || other.creates != 1 || len(a.Facts()) != 1 {
		t.Fatalf("wrong fallback: primary=%d alias=%d independent=%d", primary.creates, alias.creates, other.creates)
	}
	a.Withdraw(d.ID)
	a.Reconcile(t.Context(), nil)
	now = now.Add(DefaultGrace)
	a.Reconcile(t.Context(), nil)
	d.Endpoint.Protocol = TCP
	activate()
	if primary.creates != 2 || len(a.Facts()) != 1 {
		t.Fatal("UDP release blocked independent TCP mapping")
	}
}

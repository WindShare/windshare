package reachability

import (
	"context"
	"net/netip"
	"slices"
	"testing"
	"time"
)

func TestRenewalRetryBudgetFollowsConfirmedTerm(t *testing.T) {
	for _, tc := range []struct {
		name    string
		failure LeaseResult
		want    []int
	}{
		{"unconfirmed", LeaseResult{Status: RenewalUnconfirmed, Err: ErrInvalidResponse}, []int{60, 62, 66, 126, 128, 132}},
		{"timeout", Failed(context.DeadlineExceeded), []int{60, 62, 64, 124, 126, 128}},
		{"other invalid response", Failed(ErrInvalidResponse), []int{60, 62, 64, 124, 126, 128}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Unix(100, 0)
			start := now.Add(DefaultHeadStart)
			var updates []int
			g := &fakeGateway{renew: func(_ context.Context, req Request, _ Lease) LeaseResult {
				updates = append(updates, int(now.Sub(start)/time.Second))
				if len(updates)%3 != 0 {
					return tc.failure
				}
				return Granted(testLease(req))
			}}
			a := New(Config{Now: func() time.Time { return now }, Gateways: []Gateway{g}})
			defer a.Close(t.Context())
			for !now.After(start.Add(132 * time.Second)) {
				if err := a.SetDemand(testDemand(now)); err != nil {
					t.Fatal(err)
				}
				a.Reconcile(t.Context(), nil)
				now = now.Add(time.Second)
			}
			if !slices.Equal(updates, tc.want) || g.creates != 1 {
				t.Fatalf("renewals %v, creates %d", updates, g.creates)
			}
			last := start.Add(time.Duration(tc.want[len(tc.want)-1]) * time.Second)
			if facts := a.Facts(); len(facts) != 1 || facts[0].ExpiresAt != last.Add(DefaultLeaseTTL) {
				t.Fatal("successful renewal failed to establish a new lease term", facts)
			}
		})
	}
}

func TestUnconfirmedRenewalShortTerm(t *testing.T) {
	now := time.Unix(100, 0)
	const lifetime = 12 * time.Second
	start := now.Add(DefaultHeadStart)
	expires := start.Add(lifetime)
	g := &fakeGateway{renew: func(ctx context.Context, _ Request, _ Lease) LeaseResult {
		if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > expires.Sub(now) {
			t.Error("renewal retry outlives the confirmed lease")
		}
		return LeaseResult{Status: RenewalUnconfirmed, Err: ErrInvalidResponse}
	}}
	var events []Event
	a := New(Config{
		Now: func() time.Time { return now }, Gateways: []Gateway{g},
		LeaseTTL: lifetime, OperationTimeout: lifetime / 2,
		Observe: func(e Event) { events = append(events, e) },
	})
	defer a.Close(t.Context())
	if err := a.SetDemand(testDemand(now)); err != nil {
		t.Fatal(err)
	}
	a.Reconcile(t.Context(), nil)
	advance := func(age time.Duration) {
		now = start.Add(age)
		a.Reconcile(t.Context(), nil)
	}
	advance(0)
	advance(6 * time.Second)
	advance(8 * time.Second)
	// A retry four seconds later would hit the exact expiry boundary.
	advance(11 * time.Second)
	if len(events) != 3 || events[1].RetryAfter != 2*time.Second || events[2].Kind != "lease-renewal-exhausted" || len(a.Facts()) != 1 {
		t.Fatal("exhaustion changed the unexpired lease", events, a.Facts())
	}
	now = expires
	// Discovery can wake maintenance before the next timer tick retires the old lease.
	a.RefreshUnavailable([]GatewayNetwork{testDemand(now).Endpoint.GatewayNetwork()})
	a.Reconcile(t.Context(), nil)
	a.RefreshUnavailable([]GatewayNetwork{testDemand(now).Endpoint.GatewayNetwork()})
	advance(8*time.Second + lifetime - time.Nanosecond)
	if g.renews != 2 || g.creates != 1 || g.deletes != 0 || len(a.Facts()) != 0 {
		t.Fatalf("discovery bypassed the last possible renewal: renews=%d creates=%d deletes=%d facts=%v", g.renews, g.creates, g.deletes, a.Facts())
	}
	advance(8*time.Second + lifetime)
	if g.creates != 2 || len(a.Facts()) != 1 {
		t.Fatal("live demand did not recover when the last possible renewal expired")
	}
}

func TestUnconfirmedRenewalBoundsReinstallations(t *testing.T) {
	const lifetime = 4 * time.Second
	for _, recoverOnce := range []bool{false, true} {
		now := time.Unix(100, 0)
		g := &routedGateway{router: netip.MustParseAddr("192.168.1.1")}
		g.renew = func(_ context.Context, req Request, _ Lease) LeaseResult {
			if recoverOnce && g.renews == maxMappingRetries+1 {
				return Granted(testLease(req))
			}
			return LeaseResult{Status: RenewalUnconfirmed, Err: ErrInvalidResponse}
		}
		a := New(Config{Now: func() time.Time { return now }, Gateways: []Gateway{g}, LeaseTTL: lifetime})
		for range 120 {
			if err := a.SetDemand(testDemand(now)); err != nil {
				t.Fatal(err)
			}
			a.RefreshUnavailable([]GatewayNetwork{testDemand(now).Endpoint.GatewayNetwork()})
			a.Reconcile(t.Context(), nil)
			now = now.Add(time.Second)
		}
		want := 1 + maxMappingRetries
		if recoverOnce {
			want += maxMappingRetries
		}
		if g.creates != want || g.deletes != 0 || len(a.Facts()) != 0 {
			t.Fatalf("renewed once=%t: got %d installations, want %d, deletes=%d", recoverOnce, g.creates, want, g.deletes)
		}
		a.Close(t.Context())
	}
}

func TestUnconfirmedRenewalReleaseBeforeExpiry(t *testing.T) {
	for _, tc := range []struct {
		name        string
		revokeErr   error
		wantCreates int
	}{
		{"revoked", nil, 2},
		{"revoke failed", context.DeadlineExceeded, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Unix(100, 0)
			g := &fakeGateway{
				renew: func(context.Context, Request, Lease) LeaseResult {
					return LeaseResult{Status: RenewalUnconfirmed, Err: ErrInvalidResponse}
				},
				delete: func(context.Context, Request, Lease) error { return tc.revokeErr },
			}
			a := New(Config{Now: func() time.Time { return now }, Gateways: []Gateway{g}})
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
			step(DefaultLeaseTTL / 2)
			a.Withdraw(testDemand(now).ID)
			a.Reconcile(t.Context(), nil)
			now = now.Add(DefaultGrace)
			a.Reconcile(t.Context(), nil)
			step(0)
			step(DefaultHeadStart)
			if g.renews != 1 || g.deletes != 1 || g.creates != tc.wantCreates {
				t.Fatalf("creates=%d renews=%d deletes=%d", g.creates, g.renews, g.deletes)
			}
		})
	}
}

func TestUnconfirmedRenewalIsolatesRouterAtExpiry(t *testing.T) {
	for _, mode := range []string{"no refresh", "refresh at expiry", "refresh after expiry", "new demand after grace", "router aliases"} {
		t.Run(mode, func(t *testing.T) {
			now := time.Unix(100, 0)
			start := now.Add(DefaultHeadStart)
			primary := &routedGateway{router: netip.MustParseAddr("192.168.1.1")}
			alias := &routedGateway{router: netip.MustParseAddr("::ffff:192.168.1.1")}
			backup := &routedGateway{router: netip.MustParseAddr("192.168.1.254")}
			var selection RouterSelection
			if mode == "router aliases" {
				alias.router = netip.MustParseAddr("192.168.1.2")
				selection = RouterSelection{Server: netip.AddrPortFrom(primary.router, 5351), Group: RouterGroup{primary.router, alias.router}}
			}
			primary.renew = func(context.Context, Request, Lease) LeaseResult {
				return LeaseResult{Status: RenewalUnconfirmed, Err: ErrInvalidResponse, Router: selection}
			}
			backup.create = func(context.Context, Request) LeaseResult { return Failed(ErrUnavailable) }
			a := New(Config{Now: func() time.Time { return now }, Gateways: []Gateway{primary, alias, backup}})
			defer a.Close(t.Context())
			step := func(at time.Duration) {
				t.Helper()
				now = start.Add(at)
				if err := a.SetDemand(testDemand(now)); err != nil {
					t.Fatal(err)
				}
				a.Reconcile(t.Context(), nil)
			}
			step(-DefaultHeadStart)
			step(0)
			for _, sec := range []int{60, 62, 66, 74, 90, 110, 119} {
				step(time.Duration(sec) * time.Second)
			}
			if primary.renews != 6 || backup.creates != 0 || len(a.Facts()) != 1 {
				t.Fatal("renewal retries displaced a live lease")
			}
			now = start.Add(DefaultLeaseTTL)
			if mode == "refresh at expiry" {
				a.RefreshUnavailable([]GatewayNetwork{testDemand(now).Endpoint.GatewayNetwork()})
			}
			step(DefaultLeaseTTL)
			if backup.creates != 1 || primary.deletes != 0 || len(a.Facts()) != 0 {
				t.Fatalf("expected only independent fallback at expiry: backup=%d deletes=%d facts=%v", backup.creates, primary.deletes, a.Facts())
			}
			switch mode {
			case "refresh after expiry":
				a.RefreshUnavailable([]GatewayNetwork{testDemand(now).Endpoint.GatewayNetwork()})
			case "new demand after grace":
				a.Withdraw(testDemand(now).ID)
				a.Reconcile(t.Context(), nil)
				now = now.Add(DefaultGrace)
				a.Reconcile(t.Context(), nil)
			}
			step(DefaultLeaseTTL + DefaultGrace)
			retryAt := 110*time.Second + DefaultLeaseTTL
			step(retryAt - time.Nanosecond)
			if primary.creates != 1 || alias.creates != 0 || len(a.Facts()) != 0 {
				t.Fatal("renewal evidence lost before its deadline")
			}
			step(retryAt)
			if primary.creates != 2 || alias.creates != 0 || len(a.Facts()) != 1 {
				t.Fatal("renewal retries exhausted the router's creation budget")
			}
		})
	}
}

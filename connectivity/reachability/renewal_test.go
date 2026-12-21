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
		{"unconfirmed", UnconfirmedRenewal(ErrInvalidResponse, RetryWithBackoff), []int{60, 62, 66, 126, 128, 132}},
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
		return UnconfirmedRenewal(ErrInvalidResponse, RetryWithBackoff)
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

func TestFailedRenewalTermsBoundReinstallations(t *testing.T) {
	// Only one attempt fits per term, so each outcome represents a distinct lease.
	const lifetime = 2 * initialRenewalBackoff
	expiry := UnconfirmedRenewal(ErrInvalidResponse, RetryWithBackoff)
	unresolved := UnresolvedWrite(MappingEvidence{Source: UnknownWrite}, ErrInvalidResponse)
	absent := Lost(ErrLeaseLost)
	conflict := Lost(ErrLeaseLost)
	conflict.RejectedPorts = []PortRejection{{ServicePort: ServicePort{ServiceID: "wan", ExternalPort: testLease(Request{}).External.Port()}}}
	for _, tc := range []struct {
		name        string
		failures    []LeaseResult
		recoverOnce bool
	}{
		{"expired", []LeaseResult{expiry}, false},
		{"lost with possible write", []LeaseResult{unresolved}, false},
		{"confirmed absent", []LeaseResult{absent}, false},
		{"port refused", []LeaseResult{conflict}, false},
		{"alternating", []LeaseResult{unresolved, expiry, absent}, false},
		{"renewed after expiry", []LeaseResult{expiry}, true},
		{"renewed after mixed failures", []LeaseResult{expiry, absent, unresolved}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Unix(100, 0)
			g := &routedGateway{router: netip.MustParseAddr("192.168.1.1")}
			g.renew = func(_ context.Context, req Request, _ Lease) LeaseResult {
				if tc.recoverOnce && g.renews == maxMappingRetries+1 {
					return Granted(testLease(req))
				}
				return tc.failures[(g.renews-1)%len(tc.failures)]
			}
			var exhausted int
			a := New(Config{Now: func() time.Time { return now }, Gateways: []Gateway{g}, LeaseTTL: lifetime, Observe: func(event Event) {
				if event.Kind == "lease-mapping-recovery-exhausted" {
					exhausted++
				}
			}})
			defer a.Close(t.Context())
			for end := now.Add(2 * DefaultDemandTTL); now.Before(end); now = now.Add(time.Second) {
				d := testDemand(now)
				if err := a.SetDemand(d); err != nil {
					t.Fatal(err)
				}
				a.RefreshUnavailable([]GatewayNetwork{d.Endpoint.GatewayNetwork()})
				a.Reconcile(t.Context(), nil)
			}
			want := 1 + maxMappingRetries
			if tc.recoverOnce {
				want += maxMappingRetries
			}
			if g.creates != want || exhausted != 1 || g.deletes != 0 || len(a.Facts()) != 0 {
				t.Fatalf("got %d installations, want %d, exhausted=%d deletes=%d facts=%v", g.creates, want, exhausted, g.deletes, a.Facts())
			}
		})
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
					return UnconfirmedRenewal(ErrInvalidResponse, RetryWithBackoff)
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
	for _, mode := range []string{"no refresh", "refresh at expiry", "refresh after expiry", "new demand after grace", "router aliases", "late maintenance"} {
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
				result := UnconfirmedRenewal(ErrInvalidResponse, RetryWithBackoff)
				result.Router = selection
				return result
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
			retryAt := 110*time.Second + DefaultLeaseTTL
			if mode == "late maintenance" {
				// A sleeping machine may miss both the grant and the last possible write expiring.
				step(retryAt)
				if primary.creates != 2 || primary.renews != 6 || backup.creates != 0 || len(a.Facts()) != 1 {
					t.Fatal("late maintenance restarted an elapsed exclusion", primary.creates, primary.renews, backup.creates)
				}
				return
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

func TestFailedTermExhaustionIsolatesRouterAndPreservesLastWrite(t *testing.T) {
	const lifetime = 12 * time.Second
	const finalHold = 3 * lifetime
	now := time.Unix(1000, 0)
	primary := &fakeGateway{}
	server := netip.MustParseAddr("192.168.1.1")
	alias := &routedGateway{router: netip.MustParseAddr("192.168.1.2")}
	backup := &routedGateway{router: netip.MustParseAddr("192.168.1.254")}
	selection := RouterSelection{Server: netip.AddrPortFrom(server, 5351), Group: RouterGroup{server, alias.router}}
	primary.create = func(_ context.Context, req Request) LeaseResult {
		result := Granted(testLease(req))
		result.Router = selection
		return result
	}
	primary.renew = func(context.Context, Request, Lease) LeaseResult {
		// The retry resolves the first ambiguous write within the same term.
		result := Lost(ErrLeaseLost)
		if primary.renews%2 == 1 {
			result = UnconfirmedRenewal(ErrInvalidResponse, RetryWithBackoff)
		} else if primary.creates == 1 {
			// Even a rejected grant identifies the selected router group.
			result = Granted(Lease{})
		} else if primary.creates == 1+maxMappingRetries {
			result = UnresolvedWrite(MappingEvidence{Source: FailedMappingRollback, Lifetime: finalHold}, ErrInvalidResponse)
		}
		result.Router = selection
		return result
	}
	var exhausted Event
	a := New(Config{Now: func() time.Time { return now }, Gateways: []Gateway{primary, alias, backup}, LeaseTTL: lifetime, Observe: func(e Event) {
		if e.Kind == recoveryExhaustedEvent {
			exhausted = e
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
	for i := range 1 + maxMappingRetries {
		step(lifetime / 2)
		if primary.creates != i+1 || len(a.Facts()) != 1 || exhausted.Kind != "" {
			t.Fatal("live renewal consumed a reinstallation", primary.creates, a.Facts(), exhausted)
		}
		step(initialRenewalBackoff)
		step(0)
	}
	if exhausted.GatewayID != selection.Server.String() || exhausted.CreationHold != finalHold || exhausted.RetryAfter != 0 || backup.creates != 1 {
		t.Fatal("last write lost its hold or stopped independent fallback", exhausted, backup.creates)
	}
	// The hold ends while the same resource is active. Losing the backup
	// must not replenish the primary or one of its other control addresses.
	for range 2 * finalHold / lifetime {
		step(lifetime / 2)
	}
	backup.renew = func(context.Context, Request, Lease) LeaseResult { return Lost(ErrLeaseLost) }
	step(lifetime / 2)
	step(0)
	if primary.creates != 1+maxMappingRetries || alias.creates != 0 || backup.creates != 2 {
		t.Fatal("exhaustion did not follow the router", primary.creates, alias.creates, backup.creates)
	}
}

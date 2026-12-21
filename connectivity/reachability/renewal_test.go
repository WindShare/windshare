package reachability

import (
	"context"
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
	if g.renews != 2 || g.creates != 2 || g.deletes != 0 || len(a.Facts()) != 1 {
		t.Fatalf("lost discovery wake at expiry: renews=%d creates=%d deletes=%d facts=%v", g.renews, g.creates, g.deletes, a.Facts())
	}
}

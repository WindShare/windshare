package reachability

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestGatewayDiagnosticsDoNotControlScheduling(t *testing.T) {
	now := time.Unix(1000, 0)
	// Failed sub-operations can carry both diagnostics even when the live
	// operation was neither canceled nor told to withdraw its lease.
	diagnostic := errors.Join(context.Canceled, ErrLeaseLost)
	first := &fakeGateway{create: func(context.Context, Request) LeaseResult {
		return Failed(diagnostic)
	}}
	second := &fakeGateway{renew: func(context.Context, Request, Lease) LeaseResult {
		return Failed(diagnostic)
	}}
	var failures int
	a := New(Config{
		Now:      func() time.Time { return now },
		Gateways: []Gateway{first, second},
		Observe: func(event Event) {
			if event.Kind == "lease-failed" && errors.Is(event.Error, context.Canceled) && errors.Is(event.Error, ErrLeaseLost) {
				failures++
			}
		},
	})
	defer a.Close(t.Context())
	step := func(delta time.Duration) bool {
		t.Helper()
		now = now.Add(delta)
		if err := a.SetDemand(testDemand(now)); err != nil {
			t.Fatal(err)
		}
		return a.Reconcile(t.Context(), nil).FallbackPending
	}
	step(0)
	if !step(DefaultHeadStart) {
		t.Fatal("diagnostic cancellation suppressed independent fallback")
	}
	step(0)
	original := a.Facts()
	if len(original) != 1 || first.creates != 1 || second.creates != 1 {
		t.Fatal("unexpected fallback", original, first.creates, second.creates)
	}
	step(DefaultLeaseTTL / 2)
	if facts := a.Facts(); len(facts) != 1 || facts[0] != original[0] || failures != 2 {
		t.Fatal("transient failure changed the lease or lost diagnostics", facts, failures)
	}
	second.renew = func(context.Context, Request, Lease) LeaseResult {
		return Lost(ErrInvalidResponse)
	}
	step(DefaultOperationTimeout)
	if len(a.Facts()) != 0 || second.renews != 2 {
		t.Fatal("explicit lease loss required a diagnostic marker", a.Facts(), second.renews)
	}
}

package reachability

import (
	"context"
	"io"
	"net/netip"
	"testing"
	"time"
)

func TestExhaustedRecoveryPreservesEvidenceAndIndependentFallback(t *testing.T) {
	now := time.Unix(1000, 0)
	primary := &routedGateway{router: netip.MustParseAddr("192.168.1.1")}
	alias := &routedGateway{router: netip.MustParseAddr("::ffff:192.168.1.1")}
	backup := &routedGateway{router: netip.MustParseAddr("192.168.1.254")}
	backup.create = func(context.Context, Request) LeaseResult { return Failed(ErrUnavailable) }
	const lifetime = 5 * time.Second
	const finalHold = 3 * time.Minute
	primary.create = func(context.Context, Request) LeaseResult {
		evidence := MappingEvidence{Source: FailedMappingRollback, Lifetime: lifetime}
		if primary.creates == maxMappingRetries+1 {
			evidence.Lifetime = finalHold
		}
		return UnresolvedWrite(evidence, io.ErrUnexpectedEOF)
	}
	var exhausted Event
	a := New(Config{Now: func() time.Time { return now }, Gateways: []Gateway{primary, alias, backup}, Observe: func(e Event) {
		if e.Kind == "lease-mapping-recovery-exhausted" {
			exhausted = e
		}
	}})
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
	if !step(DefaultHeadStart) || step(0) || backup.creates != 1 {
		t.Fatal("missing independent probe")
	}
	for range maxMappingRetries {
		if step(DefaultDemandTTL - time.Second) {
			t.Fatal("unexpected immediate retry")
		}
	}
	if exhausted.GatewayID != primary.router.String() || exhausted.CreationHold != finalHold || exhausted.RetryAfter != 0 {
		t.Fatal("missing final write evidence", exhausted)
	}
	expires := now.Add(finalHold)
	primary.create = nil
	backup.create = nil
	a.RefreshUnavailable([]GatewayNetwork{testDemand(now).Endpoint.GatewayNetwork()})
	step(0)
	if backup.creates != 2 || alias.creates != 0 || len(a.Facts()) != 1 {
		t.Fatal("exhausted router blocked independent recovery")
	}

	// Releasing the resource restores its budget but cannot erase the last write.
	a.Withdraw(testDemand(now).ID)
	a.Reconcile(t.Context(), nil)
	now = now.Add(DefaultGrace)
	a.Reconcile(t.Context(), nil)
	backup.create = func(context.Context, Request) LeaseResult { return Failed(ErrUnavailable) }
	step(0)
	step(DefaultHeadStart)
	for now.Before(expires) {
		step(min(DefaultDemandTTL/2, expires.Sub(now)))
		if now.Before(expires) && (primary.creates != maxMappingRetries+1 || alias.creates != 0) {
			t.Fatal("new resource ignored outstanding write")
		}
	}
	if primary.creates != maxMappingRetries+2 || len(a.Facts()) != 1 {
		t.Fatal("later demand could not recover")
	}
}

func TestRecoveryBudgetFollowsRouterAliases(t *testing.T) {
	first := netip.MustParseAddr("192.168.1.1")
	second := netip.MustParseAddr("192.168.1.2")
	independent := netip.MustParseAddr("192.168.1.3")
	now := time.Unix(1000, 0)
	var active resource
	// A DHCP response can reveal that two previously separate addresses
	// identify the same router after one already used its retry allowance.
	active.recoveryFor(first).recordCreationFailure(now)
	for range maxMappingRetries {
		active.recoveryFor(second).recordCreationFailure(now)
	}
	active.recoveryFor(independent).recordCreationFailure(now)
	group := RouterGroup{first, second}
	active.groupRecovery(group).recordCreationFailure(now)
	if !active.recoveryFor(first).exhausted() || !active.recoveryFor(second).exhausted() || active.recoveryFor(independent).exhausted() {
		t.Fatal("new aliases reset recovery or affected an independent router")
	}
	active.restoreRecovery(group)
	if active.recoveryFor(first).failedCreations != 0 || active.recoveryFor(second).failedCreations != 0 || active.recoveryFor(independent).failedCreations != 1 {
		t.Fatal("grant reset the wrong recovery budgets")
	}
}

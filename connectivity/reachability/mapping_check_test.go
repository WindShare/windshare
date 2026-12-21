package reachability

import (
	"context"
	"errors"
	"io"
	"net/netip"
	"testing"
	"time"
)

func TestMappingRecoveryResetsOnlyOnTheSuccessfulRouter(t *testing.T) {
	const lifetime = 10 * time.Second
	now := time.Unix(1000, 0)
	primary := &routedGateway{router: netip.MustParseAddr("192.168.1.1")}
	backup := &routedGateway{router: netip.MustParseAddr("192.168.1.254")}
	var primaryChecks, backupChecks int
	lostRollback := func(checks *int) error {
		return &UnconfirmedMapping{
			Evidence: FailedMappingRollback,
			Cause:    errors.Join(ErrLeaseLost, io.ErrUnexpectedEOF),
			CheckAbsent: func(context.Context) (bool, error) {
				*checks++
				return true, nil
			},
		}
	}
	primary.create = func(context.Context, Request) (Lease, error) {
		return Lease{}, lostRollback(&primaryChecks)
	}
	backup.create = func(context.Context, Request) (Lease, error) {
		return Lease{}, lostRollback(&backupChecks)
	}
	backup.renew = func(context.Context, Request, Lease) (Lease, error) {
		return Lease{}, lostRollback(&backupChecks)
	}
	a := New(Config{Now: func() time.Time { return now }, Gateways: []Gateway{primary, backup}, LeaseTTL: lifetime})
	defer a.Close(t.Context())
	if err := a.SetDemand(testDemand(now)); err != nil {
		t.Fatal(err)
	}
	step := func(delta time.Duration) bool {
		now = now.Add(delta)
		return a.Reconcile(t.Context(), nil).FallbackPending
	}
	step(0)
	step(DefaultHeadStart)
	// Stagger the holds so the primary's recovery always runs first.
	step(time.Second)
	if !step(lifetime-time.Second) || primaryChecks != 1 {
		t.Fatal("missing primary readback")
	}
	step(0)
	backup.create = nil
	if !step(time.Second) || backupChecks != 1 {
		t.Fatal("failed primary consumed independent recovery")
	}
	step(0)
	if len(a.Facts()) != 1 || primary.creates != 2 || backup.creates != 2 {
		t.Fatal("backup did not recover")
	}

	step(lifetime / 2)
	if len(a.Facts()) != 0 {
		t.Fatal("lost renewal retained the lease")
	}
	if step(lifetime/2) || primaryChecks != 1 {
		t.Fatal("backup lease replenished the primary's recovery")
	}
	if !step(lifetime/2) || backupChecks != 2 {
		t.Fatal("confirmed backup lease did not restore its recovery")
	}
	step(0)
	if len(a.Facts()) != 1 || primary.creates != 2 || backup.creates != 3 {
		t.Fatal("failed to recover the lost backup lease")
	}
}

func TestUnresolvedPermanentMappingLimitsChecksAcrossResources(t *testing.T) {
	now := time.Unix(1000, 0)
	checks := 0
	g := &routedGateway{router: netip.MustParseAddr("192.168.1.1")}
	g.create = func(context.Context, Request) (Lease, error) {
		return Lease{}, &UnconfirmedMapping{Cause: io.ErrUnexpectedEOF, CheckAbsent: func(context.Context) (bool, error) {
			checks++
			return false, context.DeadlineExceeded
		}}
	}
	a := New(Config{Now: func() time.Time { return now }, Gateways: []Gateway{g}, LeaseTTL: time.Second})
	defer a.Close(t.Context())
	for i, want := range []int{1, 2, 2} {
		d := testDemand(now)
		if err := a.SetDemand(d); err != nil {
			t.Fatal(err)
		}
		a.Reconcile(t.Context(), nil)
		now = now.Add(DefaultHeadStart)
		a.Reconcile(t.Context(), nil)
		now = now.Add(time.Second)
		a.Reconcile(t.Context(), nil)
		a.Withdraw(d.ID)
		a.Reconcile(t.Context(), nil)
		now = now.Add(DefaultGrace)
		a.Reconcile(t.Context(), nil)
		if checks != want || g.creates != 1 {
			t.Fatalf("resource %d: checks=%d want=%d creates=%d", i+1, checks, want, g.creates)
		}
	}
}

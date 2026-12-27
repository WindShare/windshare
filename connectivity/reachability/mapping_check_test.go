package reachability

import (
	"context"
	"errors"
	"io"
	"net/netip"
	"strconv"
	"sync/atomic"
	"testing"
	"time"
)

func TestMappingRecoveryResetsOnlyOnTheSuccessfulRouter(t *testing.T) {
	const lifetime = 10 * time.Second
	now := time.Unix(1000, 0)
	primary := &routedGateway{router: netip.MustParseAddr("192.168.1.1")}
	backup := &routedGateway{router: netip.MustParseAddr("192.168.1.254")}
	var primaryChecks, backupChecks int
	lostRollback := func(checks *int) LeaseResult {
		return UnresolvedWrite(MappingEvidence{
			Source: FailedMappingRollback,
			CheckAbsent: func(context.Context) (bool, error) {
				*checks++
				return true, nil
			},
		}, errors.Join(ErrLeaseLost, io.ErrUnexpectedEOF))
	}
	primary.create = func(context.Context, Request) LeaseResult {
		return lostRollback(&primaryChecks)
	}
	backup.create = func(context.Context, Request) LeaseResult {
		return lostRollback(&backupChecks)
	}
	backup.renew = func(context.Context, Request, Lease) LeaseResult {
		return lostRollback(&backupChecks)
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
	g.create = func(context.Context, Request) LeaseResult {
		return UnresolvedWrite(MappingEvidence{Source: UnattributedEntry, CheckAbsent: func(context.Context) (bool, error) {
			checks++
			return false, context.DeadlineExceeded
		}}, io.ErrUnexpectedEOF)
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

func seedMappingHistory(a *Authority, ep Endpoint, router netip.Addr, recorded time.Time, check MappingCheck) {
	for i := range DefaultCapacity {
		old := ep
		old.Local = netip.AddrPortFrom(ep.Local.Addr(), ep.Local.Port()+uint16(i+1))
		a.holds.put(holdKey{resourceKey: resourceKey{endpoint: old}}, RouterGroup{router},
			creationHold{checkAfter: recorded.Add(DefaultLeaseTTL), checkAbsent: check})
	}
}

func TestHistoryChecksShareBudgetAcrossBlockedDownloads(t *testing.T) {
	now := time.Unix(1000, 0)
	g := &routedGateway{router: netip.MustParseAddr("192.168.1.1")}
	var reads atomic.Int32
	var checked []Endpoint
	a := New(Config{Now: func() time.Time { return now }, Gateways: []Gateway{g}, Observe: func(event Event) {
		switch event.Kind {
		case "lease-mapping-present", "lease-mapping-check-failed", "lease-mapping-absent":
			checked = append(checked, event.Endpoint)
		}
	}})
	defer a.Close(t.Context())
	d := testDemand(now)
	seedMappingHistory(a, d.Endpoint, g.router, now.Add(-DefaultLeaseTTL), func(context.Context) (bool, error) {
		switch reads.Add(1) {
		case 1:
			return false, nil
		case 2:
			return true, context.DeadlineExceeded
		default:
			return true, nil
		}
	})
	const downloads = 12
	demand := func() {
		t.Helper()
		for i := range downloads {
			next := d
			next.ID = strconv.Itoa(i)
			next.Endpoint.Local = netip.AddrPortFrom(d.Endpoint.Local.Addr(), d.Endpoint.Local.Port()-uint16(i))
			next.Until = now.Add(DefaultDemandTTL)
			if err := a.SetDemand(next); err != nil {
				t.Fatal(err)
			}
		}
	}
	demand()
	a.Reconcile(t.Context(), nil)
	now = now.Add(DefaultHeadStart)
	for i := range 6 {
		if a.Reconcile(t.Context(), nil).FallbackPending || reads.Load() != int32(min(i+1, 2)) || g.creates != 0 {
			t.Fatalf("pass %d: reads=%d creates=%d", i, reads.Load(), g.creates)
		}
		now = now.Add(DefaultDemandTTL / 2)
		demand()
		a.RefreshUnavailable([]GatewayNetwork{d.Endpoint.GatewayNetwork()})
	}
	if len(checked) != 2 || checked[0] == checked[1] {
		t.Fatalf("wanted two distinct historical mappings, got %v", checked)
	}
	for i := range downloads {
		a.Withdraw(strconv.Itoa(i))
	}
	a.Reconcile(t.Context(), nil)
	now = now.Add(time.Second)
	demand()
	a.Reconcile(t.Context(), nil)
	if reads.Load() != 2 || g.creates != 0 {
		t.Fatal("grace handoff replenished capacity checks")
	}

	// A historical read cannot consume both chances for the old listener.
	for i := range downloads {
		a.Withdraw(strconv.Itoa(i))
	}
	d.Endpoint = checked[0]
	d.Until = now.Add(DefaultDemandTTL)
	if err := a.SetDemand(d); err != nil {
		t.Fatal(err)
	}
	a.Reconcile(t.Context(), nil)
	now = now.Add(DefaultHeadStart)
	if !a.Reconcile(t.Context(), nil).FallbackPending || reads.Load() != 3 || len(checked) != 3 || checked[2] != d.Endpoint {
		t.Fatal("old endpoint lost its own read", checked)
	}
	a.Reconcile(t.Context(), nil)
	if len(a.Facts()) != 1 || g.creates != 1 {
		t.Fatal("old endpoint did not recover")
	}
}

func TestHistoryChecksOnlyForBlockedRoute(t *testing.T) {
	for _, scenario := range []string{"other egress", "replacement link", "independent gateway", "same endpoint held", "unlocated", "before allowed time", "withdrawn"} {
		t.Run(scenario, func(t *testing.T) {
			now := time.Unix(1000, 0)
			primary := &routedGateway{router: netip.MustParseAddr("192.168.1.1")}
			backup := &routedGateway{router: netip.MustParseAddr("192.168.1.254")}
			gateways := []Gateway{primary}
			if scenario == "independent gateway" {
				gateways = append(gateways, backup)
			}
			a := New(Config{Now: func() time.Time { return now }, Gateways: gateways})
			defer a.Close(t.Context())
			d := testDemand(now)
			history := d.Endpoint
			recorded := now.Add(-DefaultLeaseTTL)
			checks := 0
			check := func(context.Context) (bool, error) { checks++; return true, nil }
			switch scenario {
			case "other egress":
				history.Egress = "8"
			case "same endpoint held":
				a.holds.put(holdKey{resourceKey: resourceKey{endpoint: d.Endpoint}}, RouterGroup{primary.router}, creationHold{expires: now.Add(DefaultLeaseTTL)})
			case "unlocated":
				check = nil
			case "before allowed time":
				recorded = now
			}
			seedMappingHistory(a, history, primary.router, recorded, check)
			if scenario == "replacement link" {
				a.RetireSockets(history.Generation, retainedRouter{})
				d.Endpoint.Generation++
			}
			if err := a.SetDemand(d); err != nil {
				t.Fatal(err)
			}
			a.Reconcile(t.Context(), nil)
			if scenario == "withdrawn" {
				a.Withdraw(d.ID)
			}
			now = now.Add(DefaultHeadStart)
			a.Reconcile(t.Context(), nil)
			a.Reconcile(t.Context(), nil)
			if checks != 0 {
				t.Fatalf("unnecessary history checks: %d", checks)
			}
			switch scenario {
			case "other egress", "replacement link":
				if primary.creates != 1 {
					t.Fatal("independent route blocked")
				}
			case "independent gateway":
				if backup.creates != 1 || primary.creates != 0 {
					t.Fatal("independent gateway delayed")
				}
			default:
				if primary.creates != 0 {
					t.Fatal("unconfirmed mapping allowed a write")
				}
			}
		})
	}
}

func TestHistoryCheckCancelledWithDemand(t *testing.T) {
	now := time.Unix(1000, 0)
	g := &routedGateway{router: netip.MustParseAddr("192.168.1.1")}
	a := New(Config{Now: func() time.Time { return now }, Gateways: []Gateway{g}})
	defer a.Close(t.Context())
	d := testDemand(now)
	checks := 0
	seedMappingHistory(a, d.Endpoint, g.router, now.Add(-DefaultLeaseTTL), func(ctx context.Context) (bool, error) {
		checks++
		a.Withdraw(d.ID)
		if !errors.Is(ctx.Err(), context.Canceled) {
			t.Errorf("read outlived demand: %v", ctx.Err())
		}
		return false, ctx.Err()
	})
	if err := a.SetDemand(d); err != nil {
		t.Fatal(err)
	}
	a.Reconcile(t.Context(), nil)
	now = now.Add(DefaultHeadStart)
	if a.Reconcile(t.Context(), nil).FallbackPending {
		t.Fatal("withdrawal scheduled creation")
	}
	a.Reconcile(t.Context(), nil)
	now = now.Add(DefaultGrace)
	a.Reconcile(t.Context(), nil)
	if checks != 1 || g.creates != 0 || len(a.holds[resourceKey{endpoint: d.Endpoint}.router(g.router)]) != DefaultCapacity {
		t.Fatal("cancellation retired evidence or started another operation", checks, g.creates)
	}
}

func TestHistoryCheckRespectsWriteRecoveryBudget(t *testing.T) {
	for _, tc := range []struct {
		name       string
		failures   int
		wantChecks int
	}{
		{"backoff", 2, 1},
		{"exhausted", maxMappingRetries + 1, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Unix(1000, 0)
			g := &routedGateway{router: netip.MustParseAddr("192.168.1.1")}
			a := New(Config{Now: func() time.Time { return now }, Gateways: []Gateway{g}})
			defer a.Close(t.Context())
			d := testDemand(now)
			checks := 0
			seedMappingHistory(a, d.Endpoint, g.router, now.Add(-DefaultLeaseTTL), func(context.Context) (bool, error) {
				checks++
				return true, nil
			})
			if err := a.SetDemand(d); err != nil {
				t.Fatal(err)
			}
			a.Reconcile(t.Context(), nil)
			budget := a.resources[resourceKey{endpoint: d.Endpoint}].recoveryFor(g.router)
			for range tc.failures {
				budget.recordCreationFailure(now)
			}
			now = now.Add(DefaultHeadStart)
			a.Reconcile(t.Context(), nil)
			if checks != 0 || g.creates != 0 {
				t.Fatal("probed before write recovery was eligible")
			}
			now = budget.retryAt
			d.Until = now.Add(DefaultDemandTTL)
			if err := a.SetDemand(d); err != nil {
				t.Fatal(err)
			}
			a.RefreshUnavailable([]GatewayNetwork{d.Endpoint.GatewayNetwork()})
			a.Reconcile(t.Context(), nil)
			a.Reconcile(t.Context(), nil)
			if checks != tc.wantChecks || g.creates != tc.wantChecks {
				t.Fatalf("checks=%d creates=%d, want %d each", checks, g.creates, tc.wantChecks)
			}
		})
	}
}

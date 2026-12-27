package reachability

import (
	"context"
	"io"
	"net/netip"
	"sync/atomic"
	"testing"
	"time"
)

func TestPortConflictScopeAndRecovery(t *testing.T) {
	const assigned = 53001
	now := time.Unix(1000, 0)
	original := testDemand(now)
	g := &routedGateway{router: netip.MustParseAddr("192.168.1.1")}
	backup := &routedGateway{router: netip.MustParseAddr("192.168.1.254")}
	var checks atomic.Int32
	g.create = func(_ context.Context, req Request) LeaseResult {
		if req.Endpoint != original.Endpoint {
			if req.Endpoint.Local.Port() == assigned && req.Endpoint.Protocol == UDP && req.Endpoint.Egress == original.Endpoint.Egress {
				t.Error("different listener bypassed the occupied external port")
			}
			return Granted(testLease(req))
		}
		lost := UnresolvedWrite(MappingEvidence{}, io.ErrUnexpectedEOF)
		lost.DisputedPort = &PortConflict{ExternalPort: assigned, CheckAbsent: func(context.Context) (bool, error) {
			checks.Add(1)
			return false, nil
		}}
		return lost
	}
	a := New(Config{Now: func() time.Time { return now }, Gateways: []Gateway{g, backup}})
	defer a.Close(t.Context())
	demand := func(d Demand) {
		t.Helper()
		d.Until = now.Add(DefaultDemandTTL)
		if err := a.SetDemand(d); err != nil {
			t.Fatal(err)
		}
	}
	step := func(delta time.Duration) bool {
		now = now.Add(delta)
		return a.Reconcile(t.Context(), nil).FallbackPending
	}
	demand(original)
	step(0)
	if !step(DefaultHeadStart) {
		t.Fatal("conflict delayed the independent router")
	}
	step(0)
	if backup.creates != 1 || checks.Load() != 0 || len(a.Facts()) != 1 {
		t.Fatal("backup displaced by conflict check")
	}
	a.Withdraw(original.ID)
	step(0)
	step(DefaultGrace)
	step(DefaultLeaseTTL)
	if checks.Load() != 0 {
		t.Fatal("read without demand")
	}

	// The assigned port differs from the original local port. Another
	// listener requesting it must still respect the same router's evidence.
	for _, tc := range []struct {
		id       string
		port     uint16
		protocol Protocol
		egress   string
	}{
		{"same external port", assigned, UDP, "7"},
		{"other protocol", assigned, TCP, "7"},
		{"other port", assigned + 1, UDP, "7"},
		{"other egress", assigned, UDP, "8"},
	} {
		d := original
		d.ID = tc.id
		d.Endpoint.Generation++
		d.Endpoint.Local = netip.AddrPortFrom(netip.MustParseAddr("192.168.1.6"), tc.port)
		d.Endpoint.Protocol = tc.protocol
		d.Endpoint.Egress = tc.egress
		demand(d)
	}
	step(0)
	step(DefaultHeadStart)
	if g.creates != 4 || backup.creates != 2 || len(a.Facts()) != 4 || checks.Load() != 0 {
		t.Fatal("wrong conflict scope", g.creates, backup.creates, a.Facts(), checks.Load())
	}
}

func TestConflictSharesVacancyReadAcrossListeners(t *testing.T) {
	now := time.Unix(1000, 0)
	g := &routedGateway{router: netip.MustParseAddr("192.168.1.1")}
	var checks atomic.Int32
	g.create = func(_ context.Context, req Request) LeaseResult {
		lost := Lost(ErrLeaseLost)
		lost.DisputedPort = &PortConflict{ExternalPort: req.Endpoint.Local.Port(), CheckAbsent: func(context.Context) (bool, error) {
			checks.Add(1)
			return false, nil
		}}
		return lost
	}
	a := New(Config{Now: func() time.Time { return now }, Gateways: []Gateway{g}})
	defer a.Close(t.Context())
	step := func(delta time.Duration, listeners int) {
		t.Helper()
		now = now.Add(delta)
		for i := range listeners {
			d := testDemand(now)
			d.Endpoint.Generation += uint64(i)
			d.Endpoint.Local = netip.AddrPortFrom(netip.AddrFrom4([4]byte{192, 168, 1, byte(5 + i)}), 4000)
			d.ID = d.Endpoint.Local.String()
			if err := a.SetDemand(d); err != nil {
				t.Fatal(err)
			}
		}
		a.Reconcile(t.Context(), nil)
	}
	step(0, 1)
	step(DefaultHeadStart, 1)
	step(time.Second, 3)
	step(DefaultLeaseTTL, 3)
	step(time.Second, 3)
	if checks.Load() != 1 || g.creates != 1 {
		t.Fatal("duplicated conflict recovery", checks.Load(), g.creates)
	}
}

func TestSharedRejectionClearsOnlyTheOriginatingCandidate(t *testing.T) {
	now := time.Unix(1000, 0)
	router := netip.MustParseAddr("192.168.1.1")
	first, owner := &routedGateway{router: router}, &routedGateway{router: router}
	first.create = func(context.Context, Request) LeaseResult { return Failed(ErrUnavailable) }
	var checks, arrivals atomic.Int32
	ready := make(chan struct{})
	owner.create = func(ctx context.Context, request Request) LeaseResult {
		if checks.Load() != 0 {
			if request.PortExcluded("wan", 4000) {
				t.Error("one vacancy check left duplicate exclusions")
			}
			return Granted(testLease(request))
		}
		// Both listeners must enter before either rejection reaches Authority.
		if arrivals.Add(1) == 2 {
			close(ready)
		}
		select {
		case <-ready:
		case <-ctx.Done():
			t.Error("listeners did not overlap")
			return Failed(ctx.Err())
		}
		result := Failed(ErrUnavailable)
		result.RejectedPorts = []PortRejection{{
			ServiceID:    "wan",
			ExternalPort: 4000,
			CheckAbsent:  func(context.Context) (bool, error) { checks.Add(1); return true, nil },
		}}
		return result
	}
	a := New(Config{Now: func() time.Time { return now }, Gateways: []Gateway{first, owner}})
	defer a.Close(t.Context())
	step := func(delta time.Duration) {
		t.Helper()
		now = now.Add(delta)
		for _, addr := range []string{"192.168.1.5:4000", "192.168.1.6:4000"} {
			d := testDemand(now)
			d.ID, d.Endpoint.Local = addr, netip.MustParseAddrPort(addr)
			if err := a.SetDemand(d); err != nil {
				t.Fatal(err)
			}
		}
		a.Reconcile(t.Context(), nil)
	}
	step(0)
	step(DefaultHeadStart)
	step(0)
	step(DefaultLeaseTTL)
	step(0)
	if checks.Load() != 1 || first.creates != 2 || owner.creates != 4 || len(a.Facts()) != 2 {
		t.Fatal("unexpected recovery", checks.Load(), first.creates, owner.creates, a.Facts())
	}
}

type retainedRouter netip.Addr

func (r retainedRouter) PreservesGateway(_ int, gateway netip.Addr) bool {
	return gateway == netip.Addr(r)
}

func TestPortHistoryOutlivesLastAllocationOnlyOnContinuousRouter(t *testing.T) {
	now := time.Unix(1000, 0)
	d := testDemand(now)
	const port = 53001
	router := netip.MustParseAddr("192.168.1.1")
	for _, tc := range []struct {
		name      string
		retained  netip.Addr
		wantCalls int
	}{
		{"continuous gateway", router, 1},
		{"replacement gateway", netip.MustParseAddr("192.168.1.254"), 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := &routedGateway{router: router}
			g.create = func(_ context.Context, req Request) LeaseResult {
				if req.Endpoint == d.Endpoint {
					lost := Lost(ErrLeaseLost)
					lost.DisputedPort = &PortConflict{ExternalPort: port}
					return lost
				}
				return Granted(testLease(req))
			}
			clock := now
			cfg := Config{Now: func() time.Time { return clock }, Gateways: []Gateway{g}}
			a := New(cfg)
			run := func(d Demand) {
				t.Helper()
				if err := a.SetDemand(d); err != nil {
					t.Fatal(err)
				}
				a.Reconcile(t.Context(), nil)
				clock = clock.Add(DefaultHeadStart)
				a.Reconcile(t.Context(), nil)
			}
			run(d)
			a.RetireSockets(d.Endpoint.Generation, retainedRouter(tc.retained))
			next := a.Successor(cfg)
			a.Close(t.Context())
			a = next
			defer a.Close(t.Context())
			fresh := d
			fresh.Endpoint.Generation++
			fresh.Endpoint.Local = netip.AddrPortFrom(d.Endpoint.Local.Addr(), port)
			run(fresh)
			if g.creates != tc.wantCalls {
				t.Fatal("incorrect inherited conflict", g.creates)
			}
		})
	}
}

func TestLatePortEvidenceCannotFollowReusedInterface(t *testing.T) {
	now := time.Unix(1000, 0)
	d := testDemand(now)
	g := &routedGateway{router: netip.MustParseAddr("192.168.1.1")}
	a := New(Config{Now: func() time.Time { return now }, Gateways: []Gateway{g}})
	defer a.Close(t.Context())
	g.create = func(_ context.Context, req Request) LeaseResult {
		if req.Endpoint == d.Endpoint {
			a.Withdraw(d.ID)
			a.RetainGateways(retainedRouter{})
			lost := Lost(ErrLeaseLost)
			lost.RejectedPorts = []PortRejection{{ServiceID: "wan", ExternalPort: 4000}}
			lost.DisputedPort = &PortConflict{ExternalPort: 53001}
			return lost
		}
		if len(req.ExcludedPorts) != 0 {
			t.Error("late reply contaminated the new network", req.ExcludedPorts)
		}
		return Granted(testLease(req))
	}
	fresh := d
	fresh.Endpoint.Generation++
	fresh.Endpoint.Local = netip.MustParseAddrPort("192.168.1.6:53001")
	for _, demand := range []Demand{d, fresh} {
		if err := a.SetDemand(demand); err != nil {
			t.Fatal(err)
		}
		a.Reconcile(t.Context(), nil)
		now = now.Add(DefaultHeadStart)
		a.Reconcile(t.Context(), nil)
	}
	if len(a.Facts()) != 1 {
		t.Fatal("late conflict suppressed the new mapping")
	}
}

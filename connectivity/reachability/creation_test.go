package reachability

import (
	"context"
	"errors"
	"io"
	"net/netip"
	"testing"
	"time"
)

func TestUnconfirmedCreationDefersGatewayWrites(t *testing.T) {
	const lifetime = 10 * time.Second
	for _, tc := range []struct {
		name                        string
		cause                       error
		refreshDuring, refreshAfter bool
	}{
		{"lost last reply", io.ErrUnexpectedEOF, false, false},
		{"timeout", context.DeadlineExceeded, false, false},
		{"cancellation", context.Canceled, false, false},
		{"in-flight refresh", io.ErrUnexpectedEOF, true, false},
		{"later refresh", io.ErrUnexpectedEOF, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Unix(1000, 0)
			var a *Authority
			var failure Event
			first := &fakeGateway{create: func(context.Context, Request) (Lease, error) {
				if tc.refreshDuring {
					a.RefreshUnavailable()
				}
				return Lease{}, errors.Join(ErrCreationUnconfirmed, tc.cause)
			}}
			backup := &fakeGateway{}
			gateways := []Gateway{first}
			if tc.refreshDuring || tc.refreshAfter {
				// A catalog rewind must not authorize an unidentified alternative.
				gateways = append(gateways, backup)
			}
			a = New(Config{
				Now: func() time.Time { return now }, LeaseTTL: lifetime, Gateways: gateways,
				Observe: func(event Event) {
					if event.Kind == "lease-creation-unconfirmed" {
						failure = event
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
			if a.Reconcile(t.Context(), nil).FallbackPending {
				t.Fatal("unconfirmed write requested immediate fallback")
			}
			if failure.CreationHold != lifetime || failure.RetryAfter != 0 || !errors.Is(failure.Error, tc.cause) || failure.Endpoint != d.Endpoint {
				t.Fatal("lost creation cause or mislabeled hold time", failure)
			}
			first.create = nil
			if tc.refreshAfter {
				a.RefreshUnavailable()
			}
			now = now.Add(lifetime - time.Nanosecond)
			a.Reconcile(t.Context(), nil)
			if first.creates != 1 || backup.creates != 0 || len(a.Facts()) != 0 {
				t.Fatal("unconfirmed creation was replayed or published")
			}
			now = now.Add(time.Nanosecond)
			a.Reconcile(t.Context(), nil)
			if first.creates != 2 || backup.creates != 0 || len(a.Facts()) != 1 {
				t.Fatal("live demand did not recover after the requested term")
			}
		})
	}
}

type routedGateway struct {
	fakeGateway
	router netip.Addr
}

func (g *routedGateway) CreationRouter() netip.Addr { return g.router }

func TestCreationHoldSkipsOnlyConflictingRouters(t *testing.T) {
	const lifetime = 12 * time.Second
	now := time.Unix(1000, 0)
	primary := &routedGateway{router: netip.MustParseAddr("192.168.1.1")}
	primary.create = func(context.Context, Request) (Lease, error) {
		return Lease{}, errors.Join(ErrCreationUnconfirmed, io.ErrUnexpectedEOF)
	}
	alias := &routedGateway{router: netip.MustParseAddr("::ffff:192.168.1.1")}
	other := &routedGateway{router: netip.MustParseAddr("192.168.1.254")}
	other.create = func(context.Context, Request) (Lease, error) { return Lease{}, ErrUnavailable }
	a := New(Config{Now: func() time.Time { return now }, Gateways: []Gateway{primary, alias, other}, LeaseTTL: lifetime})
	defer a.Close(t.Context())
	if err := a.SetDemand(testDemand(now)); err != nil {
		t.Fatal(err)
	}
	reconcile := func() bool { return a.Reconcile(t.Context(), nil).FallbackPending }
	reconcile()
	now = now.Add(DefaultHeadStart)
	if !reconcile() || other.creates != 0 {
		t.Fatal("expected one step and immediate independent fallback")
	}
	if reconcile() || alias.creates != 0 || other.creates != 1 {
		t.Fatal("wrong fallback")
	}
	a.RefreshUnavailable()
	if reconcile() || primary.creates != 1 || alias.creates != 0 || other.creates != 2 {
		t.Fatal("refresh lost replay protection or independent fallback")
	}
	primary.create = nil
	now = now.Add(lifetime)
	if reconcile() || primary.creates != 2 || other.creates != 2 || len(a.Facts()) != 1 {
		t.Fatal("did not retry only the deferred candidate")
	}
}

func TestCreationHoldOutlivesGraceWithoutOccupyingCapacity(t *testing.T) {
	const lifetime = 20 * time.Second
	now := time.Unix(1000, 0)
	g := &fakeGateway{create: func(context.Context, Request) (Lease, error) {
		return Lease{}, errors.Join(ErrCreationUnconfirmed, io.ErrUnexpectedEOF)
	}}
	a := New(Config{Now: func() time.Time { return now }, Gateways: []Gateway{g}, Capacity: 1, LeaseTTL: lifetime})
	defer a.Close(t.Context())
	d := testDemand(now)
	activate := func(d Demand) {
		t.Helper()
		if err := a.SetDemand(d); err != nil {
			t.Fatal(err)
		}
		a.Reconcile(t.Context(), nil)
		now = now.Add(DefaultHeadStart)
		a.Reconcile(t.Context(), nil)
	}
	pause := func() {
		a.Withdraw(d.ID)
		a.Reconcile(t.Context(), nil)
		now = now.Add(DefaultGrace)
		a.Reconcile(t.Context(), nil)
	}
	activate(d)
	expires := now.Add(lifetime)
	g.create = nil
	pause()
	independent := d
	independent.Endpoint.Protocol = TCP
	activate(independent)
	if g.creates != 2 || len(a.Facts()) != 1 {
		t.Fatal("idle hold blocked a different protocol or consumed capacity")
	}
	pause()
	activate(d)
	a.RefreshUnavailable()
	now = expires.Add(-time.Nanosecond)
	a.Reconcile(t.Context(), nil)
	if g.creates != 2 || len(a.Facts()) != 0 {
		t.Fatal("resume replayed the unconfirmed write")
	}
	now = expires
	a.Reconcile(t.Context(), nil)
	if g.creates != 3 || len(a.Facts()) != 1 {
		t.Fatal("resumed demand did not recover")
	}
}

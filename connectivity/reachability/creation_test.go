package reachability

import (
	"context"
	"errors"
	"io"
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
			a = New(Config{
				Now: func() time.Time { return now }, LeaseTTL: lifetime, Gateways: []Gateway{first, backup},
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
			if failure.RetryAfter != lifetime || !errors.Is(failure.Error, tc.cause) || failure.Endpoint != d.Endpoint {
				t.Fatal("lost creation cause or retry time", failure)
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

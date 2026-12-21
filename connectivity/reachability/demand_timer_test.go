package reachability

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"
)

func TestLiveDemandTimerCancelsGatewayWork(t *testing.T) {
	for _, operation := range []string{"create", "renew-retained-direct", "expire-during-grace"} {
		t.Run(operation, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var canceled bool
				awaitExpiry := func(ctx context.Context) LeaseResult {
					<-ctx.Done()
					canceled = errors.Is(ctx.Err(), context.DeadlineExceeded)
					return Failed(ctx.Err())
				}
				g := &fakeGateway{
					create: func(ctx context.Context, request Request) LeaseResult {
						if operation == "create" {
							return awaitExpiry(ctx)
						}
						return Granted(testLease(request))
					},
					renew: func(ctx context.Context, _ Request, _ Lease) LeaseResult { return awaitExpiry(ctx) },
					delete: func(ctx context.Context, _ Request, _ Lease) error {
						if ctx.Err() != nil {
							t.Error("expiry canceled independent revocation")
						}
						return nil
					},
				}
				lifetime := 2 * time.Second
				if operation == "renew-retained-direct" {
					// Keep ownership through the cleanup grace period.
					lifetime = 8 * time.Second
				}
				a := New(Config{Gateways: []Gateway{g, g}, LeaseTTL: lifetime, OperationTimeout: 10 * time.Second})
				d := testDemand(time.Now())
				d.Until = time.Now().Add(3 * time.Second)
				if err := a.SetDemand(d); err != nil {
					t.Fatal(err)
				}
				a.Reconcile(context.Background(), nil)
				time.Sleep(DefaultHeadStart)
				if operation != "create" {
					a.Reconcile(context.Background(), nil)
					d.Direct = true
					d.RetainLease = true
					d.Until = time.Now().Add(lifetime/2 + 500*time.Millisecond)
					if err := a.SetDemand(d); err != nil {
						t.Fatal(err)
					}
					time.Sleep(lifetime / 2)
				}
				a.Reconcile(context.Background(), nil)
				if !canceled || time.Now() != d.Until {
					t.Fatal("work did not stop at live demand deadline")
				}
				a.Reconcile(context.Background(), nil)
				time.Sleep(DefaultGrace)
				a.Reconcile(context.Background(), nil)
				if len(a.Facts()) != 0 || g.creates != 1 {
					t.Fatal("expired demand authorized publication/fallback")
				}
				if operation == "expire-during-grace" && g.deletes != 0 {
					t.Fatal("cleanup used an expired handle")
				}
				if operation == "renew-retained-direct" && g.deletes != 1 {
					t.Fatal("retained direct lease escaped demand expiry")
				}
				a.Close(context.Background())
			})
		})
	}
}

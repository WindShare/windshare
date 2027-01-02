package pairing

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"

	"github.com/windshare/windshare/core/pairing"
	"github.com/windshare/windshare/core/pairing/wire"
	"github.com/windshare/windshare/engine/internal/share"
)

// Exercise the real WebSocket upgrade outside the virtual clock. Only the
// resulting failure crosses into the deterministic lease scheduler.
func refusedUpgrade(t *testing.T, status int, retryAfter string) error {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if retryAfter != "" {
			w.Header().Set("Retry-After", retryAfter)
		}
		w.WriteHeader(status)
	}))
	defer server.Close()
	service, err := Anonymous(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	_, err = dial(t.Context(), service)
	if err == nil {
		t.Fatal("unexpected upgrade")
	}
	return err
}

func interruptReconnect(pool *Pool, failures ...error) {
	connect := pool.connect
	initial := true
	pool.connect = func(ctx context.Context, service Service) (socket, error) {
		if !initial && len(failures) != 0 {
			err := failures[0]
			failures = failures[1:]
			return nil, err
		}
		initial = false
		return connect(ctx, service)
	}
}

func TestPickupRespectsUpgradeCooldown(t *testing.T) {
	throttled := refusedUpgrade(t, http.StatusTooManyRequests, "7")
	synctest.Test(t, func(t *testing.T) {
		first, resumed := newPipe(), newPipe()
		first.automatic(45)
		resumed.automatic(45)
		pool, service := testPool(t, first, resumed)
		interruptReconnect(pool, throttled)
		owner := publish(t)
		id, err := pool.Open(t.Context(), owner, service, share.SinglePickup)
		if err != nil {
			t.Fatal(err)
		}
		code, err := owner.PairingCode(id)
		if err != nil {
			t.Fatal(err)
		}
		expires := owner.PairingStatus().ExpiresAt
		// An interrupted challenge costs one attempt, however many times
		// the sender has to reconnect to prove lease ownership.
		point, _ := startReceiver(t, pool.Directory.network.Service, code)
		lease := first.recorded()[1][requestHeader:]
		first.route(lease, wire.AttemptID{1}).exchange(t, incomingEvent, point, answerOp)
		first.incoming <- nil
		time.Sleep(7*time.Second - time.Millisecond)
		synctest.Wait()
		if !owner.PairingStatus().Suspended || len(resumed.recorded()) != 0 {
			t.Fatal("did not suspend until Retry-After", owner.PairingStatus())
		}
		if _, err := owner.PairingCode(id); !errors.Is(err, pairing.ErrInactive) {
			t.Fatal("code available while suspended", err)
		}
		time.Sleep(time.Millisecond)
		synctest.Wait()
		status := owner.PairingStatus()
		if current, err := owner.PairingCode(id); err != nil || current != code || status.ExpiresAt != expires || status.Failures != 1 {
			t.Fatal("cooldown changed code, deadline or attempt accounting", status, err)
		}
	})
}

func TestPickupRecoveryEndsWithLease(t *testing.T) {
	for _, tc := range []struct {
		name      string
		status    int
		after     string
		suspended bool
	}{
		{"forbidden", http.StatusForbidden, "60", false},
		{"cooldown exceeds grant", http.StatusTooManyRequests, "60", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			refusal := refusedUpgrade(t, tc.status, tc.after)
			synctest.Test(t, func(t *testing.T) {
				first := newPipe()
				first.automatic(9)
				pool, service := testPool(t, first)
				interruptReconnect(pool, refusal)
				owner := publish(t)
				if _, err := pool.Open(t.Context(), owner, service, share.SinglePickup); err != nil {
					t.Fatal(err)
				}
				first.incoming <- nil
				synctest.Wait()
				status := owner.PairingStatus()
				if status.Suspended != tc.suspended || (!tc.suspended && status.Phase != share.PairingLost) {
					t.Fatal("wrong recovery decision", status)
				}
				time.Sleep(9 * time.Second)
				synctest.Wait()
				if status := owner.PairingStatus(); status.Phase != share.PairingLost || status.Suspended {
					t.Fatal("recovery exceeded the original lease", status)
				}
				time.Sleep(time.Minute)
				synctest.Wait()
				if _, err := owner.Ready(t.Context()); err != nil || len(pool.active) != 0 {
					t.Fatal("failed recovery retained a dial or affected link sharing", err)
				}
			})
		})
	}
}

func TestPickupCooldownDoesNotBlockRegistration(t *testing.T) {
	busy := refusedUpgrade(t, http.StatusServiceUnavailable, "30")
	synctest.Test(t, func(t *testing.T) {
		pool, service := testPool(t)
		calls := 0
		pool.connect = func(context.Context, Service) (socket, error) {
			calls++
			if calls > 1 {
				return nil, ErrDenied
			}
			return nil, busy
		}
		owner := publish(t)
		started := time.Now()
		_, err := pool.Open(t.Context(), owner, service, share.SinglePickup)
		if !errors.Is(err, ErrBusy) || calls != 1 || time.Since(started) != 0 || owner.PairingStatus().Problem != share.PairingCapacity {
			t.Fatal("first registration waited or retried", err, calls, owner.PairingStatus())
		}
		if _, err := owner.Ready(t.Context()); err != nil {
			t.Fatal(err)
		}
	})
}

func TestLogoutStopsPickupCooldown(t *testing.T) {
	throttled := refusedUpgrade(t, http.StatusTooManyRequests, "10")
	synctest.Test(t, func(t *testing.T) {
		first := newPipe()
		first.automatic(45)
		pool, service := testPool(t, first)
		interruptReconnect(pool, throttled)
		login := &pickupLogin{done: make(chan struct{}), ticket: func(string) (string, error) {
			return "account-ticket", nil
		}}
		pool.CurrentAccount = func() TicketSource { return login }
		owner := publish(t)
		if _, err := pool.Open(t.Context(), owner, service, share.ReusablePickup); err != nil {
			t.Fatal(err)
		}
		first.incoming <- nil
		synctest.Wait()
		if !owner.PairingStatus().Suspended {
			t.Fatal("expected a suspended lease")
		}
		close(login.done)
		synctest.Wait()
		if status := owner.PairingStatus(); status.Phase != share.PairingLost || status.Suspended {
			t.Fatal("logout did not interrupt backoff", status)
		}
	})
}

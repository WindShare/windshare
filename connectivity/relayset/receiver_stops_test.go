package relayset

import (
	"context"
	"errors"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	v2 "github.com/windshare/windshare/relay/protocol/v2"
	"github.com/windshare/windshare/transport/relayv2"
)

func TestReceiverStopConfirmationRefreshesOnlySkippedRoutes(t *testing.T) {
	for _, test := range []struct {
		name   string
		cached []string
	}{
		{"last alternative just stopped", []string{"a"}},
		{"previous join stopped everywhere", []string{"a", "b"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			clock := &receiverFakeClock{now: time.Unix(1, 0)}
			recovery, err := NewReceiverRecovery(ReceiverRecoveryOptions{Clock: clock, WaitTimeout: time.Second})
			if err != nil {
				t.Fatal(err)
			}
			stopped := &relayv2.RelayError{Code: v2.ErrorStopped}
			for _, endpoint := range test.cached {
				recovery.recordFailure(endpoint, stopped)
			}
			// A's receipt can expire immediately after observation. Even a
			// frozen local clock cannot turn it into a fresh confirmation.
			var a, b atomic.Int32
			config := receiverUnavailableConfig("a", "b")
			config.Dial = func(_ context.Context, dial relayv2.ReceiverConfig) (ReceiverConnection, error) {
				if dial.RelayBaseURL == "a" {
					a.Add(1)
					return nil, &relayv2.RelayError{Code: v2.ErrorNotFound, RetryAfter: time.Second}
				}
				b.Add(1)
				return nil, stopped
			}
			_, err = recovery.Replace(t.Context(), config)
			if !errors.Is(err, ErrReceiverWaitExpired) || errors.Is(err, ErrReceiverShareStopped) || a.Load() != 1 || b.Load() != 1 {
				t.Fatalf("a=%d b=%d err=%v", a.Load(), b.Load(), err)
			}
		})
	}
}

func TestReceiverStopHintsEndOnConnectionOrProbeDeadline(t *testing.T) {
	for _, connected := range []bool{false, true} {
		clock := &receiverFakeClock{now: time.Unix(1, 0)}
		recovery, err := NewReceiverRecovery(ReceiverRecoveryOptions{Clock: clock})
		if err != nil {
			t.Fatal(err)
		}
		recovery.recordFailure("a", &relayv2.RelayError{Code: v2.ErrorStopped})
		recovery.recordFailure("c", &relayv2.RelayError{Code: v2.ErrorAccessDenied})
		candidates := []string{"a", "b", "c"}
		if eligible, err := recovery.endpoints(candidates); err != nil || !slices.Equal(eligible, []string{"b"}) {
			t.Fatal(eligible, err)
		}
		if connected {
			recovery.observe("b", 1, ReceiverRecoveryConnected, 0, nil, nil)
		} else if err := clock.Wait(t.Context(), receiverStopProbeInterval); err != nil {
			t.Fatal(err)
		}
		if eligible, err := recovery.endpoints(candidates); err != nil || !slices.Equal(eligible, []string{"a", "b"}) {
			t.Fatalf("connected=%t eligible=%v err=%v", connected, eligible, err)
		}
	}
}

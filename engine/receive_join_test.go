package engine_test

import (
	"context"
	"errors"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/windshare/windshare/connectivity/relayset"
	"github.com/windshare/windshare/core/liveshare"
	"github.com/windshare/windshare/engine"
	v2 "github.com/windshare/windshare/relay/protocol/v2"
	"github.com/windshare/windshare/transport/relayv2"
)

func TestReceiveJoinFailureAdvice(t *testing.T) {
	const a, b = "https://a.example", "https://b.example"
	stopped := &relayv2.RelayError{Code: v2.ErrorStopped}
	denied := &relayv2.RelayError{Code: v2.ErrorAccessDenied}
	busy := &relayv2.RelayError{Code: v2.ErrorAdmission, RetryAfter: 300 * time.Millisecond}
	starting := &relayv2.RelayError{Code: v2.ErrorStarting, RetryAfter: 250 * time.Millisecond}
	missing := &relayv2.RelayError{Code: v2.ErrorNotFound}
	longWait := &relayv2.RelayError{Code: v2.ErrorAdmission, RetryAfter: 15 * time.Second}
	for _, tc := range []struct {
		name          string
		first, second error
		want          engine.FailureCode
		wait          time.Duration
	}{
		{"stopped and busy", stopped, busy, engine.FailureRelayUnavailable, 0},
		{"denied and busy", denied, busy, engine.FailureRelayUnavailable, 0},
		{"stopped and unreachable", stopped, &relayv2.WebSocketDialError{}, engine.FailureRelayUnavailable, 0},
		{"denied and starting", denied, starting, engine.FailureShareNotReady, 0},
		{"stopped and missing", stopped, missing, engine.FailureRelayNotFound, 0},
		{"one route cooling", stopped, longWait, engine.FailureRelayUnavailable, 0},
		{"both cooling", &relayv2.WebSocketDialError{RetryAfter: 12 * time.Second}, longWait, engine.FailureRelayUnavailable, 2 * time.Second},
		{"all stopped", stopped, stopped, engine.FailureShareStopped, 0},
		{"all denied", denied, denied, engine.FailureRelayAccessDenied, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				for _, order := range [][]string{{a, b}, {b, a}} {
					recovery, config := failingRelays(t, order, map[string]error{a: tc.first, b: tc.second})
					_, err := recovery.Join(t.Context(), config)
					if !errors.Is(err, tc.first) || !errors.Is(err, tc.second) {
						t.Fatalf("lost join evidence: %v", err)
					}
					f, ok := engine.DescribeFailure(err)
					if !ok || f.Code != tc.want || f.RetryAfter != tc.wait {
						t.Errorf("order=%v failure=%+v want=%s wait=%s", order, f, tc.want, tc.wait)
					}
					if tc.wait > 0 {
						time.Sleep(tc.wait)
						if later, _ := engine.DescribeFailure(err); later.RetryAfter != 0 {
							t.Fatalf("expired cooldown still reported: %v", later.RetryAfter)
						}
					}
				}
			})
		})
	}
}

func TestReceiveJoinDuringDirectoryCooldown(t *testing.T) {
	const known = "https://known.example"
	offline := &engine.NetworkUnavailableError{Reason: engine.NetworkDirectoryUnavailable}
	dialErr := &relayv2.WebSocketDialError{}
	for _, tc := range []struct {
		name   string
		relays []string
		want   engine.FailureCode
	}{
		{"alias only", nil, engine.FailureNetworkUnavailable},
		{"retryable relay", []string{known}, engine.FailureRelayUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				recovery, config := failingRelays(t, tc.relays, map[string]error{known: dialErr})
				config.Discovery = func() ([]string, *relayset.PendingDiscovery) {
					return nil, &relayset.PendingDiscovery{Schedule: relayset.ScheduleDiscovery(time.Minute), Cause: offline}
				}
				start := time.Now()
				_, err := recovery.Join(t.Context(), config)
				f, _ := engine.DescribeFailure(err)
				if !errors.Is(err, offline) || !engine.IsReceiveWaitExpired(err) || f.Code != tc.want || time.Since(start) != relayset.ReceiverInitialWait {
					t.Fatalf("elapsed=%v failure=%+v err=%v", time.Since(start), f, err)
				}
			})
		})
	}
}

func TestReceiveJoinAdvicePreservesReplacementDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const a, b = "https://a.example", "https://b.example"
		recovery, config := failingRelays(t, []string{a, b}, map[string]error{
			a: &relayv2.RelayError{Code: v2.ErrorStopped},
			b: &relayv2.RelayError{Code: v2.ErrorAdmission, RetryAfter: 300 * time.Millisecond},
		})
		_, err := recovery.Rejoin(t.Context(), config)
		join, ok := errors.AsType[*relayset.ReceiverJoinFailure](err)
		if !ok || !slices.Equal(join.RetryEndpoints(), []string{b}) || errors.Is(err, relayset.ErrReceiverShareStopped) {
			t.Fatalf("unexpected retry decision: %v", err)
		}
		if f, _ := engine.DescribeFailure(err); f.Code != engine.FailureRelayUnavailable {
			t.Fatalf("rejoin failure: %+v", f)
		}
		_, err = recovery.Replace(t.Context(), config)
		if f, _ := engine.DescribeFailure(err); f.Code != engine.FailureDeadline || !errors.Is(err, relayset.ErrReceiverWaitExpired) {
			t.Fatalf("replacement failure: %+v, err=%v", f, err)
		}
	})
}

func failingRelays(t *testing.T, order []string, failures map[string]error) (*relayset.ReceiverRecovery, relayset.ReceiverConfig) {
	t.Helper()
	capability, _, _ := receiveLinkFixture(t)
	capability.Relays = order
	recovery, err := relayset.NewReceiverRecovery(relayset.ReceiverRecoveryOptions{
		WaitTimeout: 10 * time.Second,
		Jitter:      func(delay time.Duration) time.Duration { return delay },
	})
	if err != nil {
		t.Fatal(err)
	}
	return recovery, relayset.ReceiverConfig{
		Receiver: liveshare.ReceiverConfig{Capability: capability},
		Dial: func(_ context.Context, c relayv2.ReceiverConfig) (relayset.ReceiverConnection, error) {
			return nil, failures[c.RelayBaseURL]
		},
	}
}

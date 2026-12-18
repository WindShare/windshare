package relayset

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/windshare/windshare/core/diagnostics"
	v2 "github.com/windshare/windshare/relay/protocol/v2"
	"github.com/windshare/windshare/transport/relayv2"
)

func TestReceiverStopConfirmationRefreshesOnlySkippedRoutes(t *testing.T) {
	for _, test := range []struct {
		name   string
		cached []string
		other  v2.ErrorCode
	}{
		{"last alternative just stopped", []string{"a"}, v2.ErrorStopped},
		{"last alternative denied access", []string{"a"}, v2.ErrorAccessDenied},
		{"previous join stopped everywhere", []string{"a", "b"}, v2.ErrorStopped},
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
				return nil, &relayv2.RelayError{Code: test.other}
			}
			_, err = recovery.Replace(t.Context(), config)
			if !errors.Is(err, ErrReceiverWaitExpired) || errors.Is(err, ErrReceiverShareStopped) || a.Load() != 1 || b.Load() != 1 {
				t.Fatalf("a=%d b=%d err=%v", a.Load(), b.Load(), err)
			}
		})
	}
}

func TestReceiverConcurrentStopDoesNotConfirmCurrentWave(t *testing.T) {
	recovery, err := NewReceiverRecovery(ReceiverRecoveryOptions{})
	if err != nil {
		t.Fatal(err)
	}
	config := receiverUnavailableConfig("a", "b")
	config.Dial = func(_ context.Context, dial relayv2.ReceiverConfig) (ReceiverConnection, error) {
		stopped := &relayv2.RelayError{Code: v2.ErrorStopped}
		if dial.RelayBaseURL == "a" {
			recovery.recordFailure("a", stopped)
			return nil, &relayv2.RelayError{Code: v2.ErrorNotFound}
		}
		return nil, stopped
	}
	_, err = recovery.Join(t.Context(), config)
	if err == nil || errors.Is(err, ErrReceiverShareStopped) {
		t.Fatalf("concurrent report counted toward current wave: %v", err)
	}
}

func TestReceiverLateLaneStopCannotReplaceCurrentReply(t *testing.T) {
	var a, b atomic.Int32
	stopped := &relayv2.RelayError{Code: v2.ErrorStopped}
	var recovery *ReceiverRecovery
	var err error
	recovery, err = NewReceiverRecovery(ReceiverRecoveryOptions{
		Observe: func(event ReceiverRecoveryObservation) {
			if event.Endpoint == "a" && event.Phase == ReceiverRecoveryTerminal && event.Attempt == 1 {
				// Inject the retired lane's hint after A's reply but before
				// the join can decide which skipped routes need confirmation.
				recovery.recordFailure("a", stopped)
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	config := receiverUnavailableConfig("a", "b")
	config.Dial = func(_ context.Context, dial relayv2.ReceiverConfig) (ReceiverConnection, error) {
		if dial.RelayBaseURL == "a" {
			a.Add(1)
		} else {
			b.Add(1)
		}
		return nil, stopped
	}
	_, err = recovery.Join(t.Context(), config)
	if !errors.Is(err, ErrReceiverShareStopped) || a.Load() != 1 || b.Load() != 1 {
		t.Fatalf("a=%d b=%d err=%v", a.Load(), b.Load(), err)
	}
}

func TestReceiverExplicitJoinRefreshesOnlyStopReports(t *testing.T) {
	clock := &receiverFakeClock{now: time.Unix(1, 0)}
	recovery, err := NewReceiverRecovery(ReceiverRecoveryOptions{Clock: clock, WaitTimeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	recovery.recordFailure("stopped", &relayv2.RelayError{Code: v2.ErrorStopped})
	recovery.recordFailure("denied", &relayv2.RelayError{Code: v2.ErrorAccessDenied})
	recovery.recordFailure("cooling", &relayv2.RelayError{Code: v2.ErrorAdmission, RetryAfter: time.Minute})
	config := receiverUnavailableConfig("stopped", "denied", "cooling", "missing")
	var probes atomic.Int32
	config.Dial = func(_ context.Context, dial relayv2.ReceiverConfig) (ReceiverConnection, error) {
		switch dial.RelayBaseURL {
		case "stopped":
			probes.Add(1)
			return nil, &relayv2.RelayError{Code: v2.ErrorStopped}
		case "missing":
			return nil, &relayv2.RelayError{Code: v2.ErrorNotFound}
		default:
			t.Errorf("unexpected dial to %s", dial.RelayBaseURL)
			return nil, &relayv2.RelayError{Code: v2.ErrorAccessDenied}
		}
	}
	if _, err = recovery.Join(t.Context(), config); !errors.Is(err, ErrReceiverUnavailable) || probes.Load() != 1 {
		t.Fatalf("join probes=%d err=%v", probes.Load(), err)
	}
	if _, err = recovery.Rejoin(t.Context(), config); !errors.Is(err, ErrReceiverUnavailable) || probes.Load() != 2 {
		t.Fatalf("rejoin probes=%d err=%v", probes.Load(), err)
	}
}

func TestReceiverStopHintsEndOnConnectionOrProbeDeadline(t *testing.T) {
	for _, connected := range []bool{false, true} {
		clock := &receiverFakeClock{now: time.Unix(1, 0)}
		stream, err := diagnostics.NewStream(8, nil)
		if err != nil {
			t.Fatal(err)
		}
		recovery, err := NewReceiverRecovery(ReceiverRecoveryOptions{Clock: clock, Diagnostics: stream.Sink()})
		if err != nil {
			t.Fatal(err)
		}
		const stopped = "https://a.example/private-path?token=secret"
		recovery.recordDialFailure(stopped, &relayv2.RelayError{Code: v2.ErrorStopped}, 1)
		recovery.recordFailure("c", &relayv2.RelayError{Code: v2.ErrorAccessDenied})
		candidates := []string{stopped, "b", "c"}
		if eligible, err := recovery.endpoints(candidates); err != nil || !slices.Equal(eligible, []string{"b"}) {
			t.Fatal(eligible, err)
		}
		reason := "stop_probe_due"
		if connected {
			reason = "stop_cleared_on_connect"
			recovery.mu.Lock()
			recovery.connectedLocked(1)
			recovery.mu.Unlock()
			recovery.recordDialFailure(stopped, &relayv2.RelayError{Code: v2.ErrorStopped}, 1)
		} else if err := clock.Wait(t.Context(), receiverStopProbeInterval, nil); err != nil {
			t.Fatal(err)
		}
		if eligible, err := recovery.endpoints(candidates); err != nil || !slices.Equal(eligible, []string{stopped, "b"}) {
			t.Fatalf("connected=%t eligible=%v err=%v", connected, eligible, err)
		}
		stream.Close()
		var transitions []string
		for record := range stream.Records() {
			if record.Name() != "receive.relay_eligibility" {
				continue
			}
			fields := record.Payload()
			raw, err := json.Marshal(fields)
			if err != nil || strings.Contains(string(raw), "private-path") || strings.Contains(string(raw), "secret") ||
				fields.Get("relay_id").Text() == "" || fields.Get("report_round").Uint() != 1 {
				t.Fatalf("unexpected relay evidence: %s (%v)", raw, err)
			}
			transitions = append(transitions, fields.Get("transition").Text())
		}
		want := []string{"stop_cached", reason}
		if connected {
			want = append(want, "stop_ignored_stale")
		}
		if !slices.Equal(transitions, want) {
			t.Fatalf("connected=%t transitions=%v", connected, transitions)
		}
	}
}

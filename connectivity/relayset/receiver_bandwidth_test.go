package relayset

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/framechannel"
	v2 "github.com/windshare/windshare/relay/protocol/v2"
	"github.com/windshare/windshare/transport/relayv2"
)

func TestReceiverBandwidthWaitOnlyBindsItsEndpoint(t *testing.T) {
	synctest.Test(t, runReceiverBandwidthWaitOnlyBindsItsEndpoint)
}

func runReceiverBandwidthWaitOnlyBindsItsEndpoint(t *testing.T) {
	clock := SystemClock{}
	start := clock.Now()
	var busy, restarting atomic.Int32
	var mu sync.Mutex
	var retries []ReceiverRecoveryObservation
	stream, err := diagnostics.NewStream(16, nil)
	if err != nil {
		t.Fatal(err)
	}
	recovery, err := NewReceiverRecovery(ReceiverRecoveryOptions{
		Clock: clock, InitialWait: time.Second, Diagnostics: stream.Sink(),
		Jitter: func(delay time.Duration) time.Duration { return delay },
		Observe: func(o ReceiverRecoveryObservation) {
			if o.Phase == ReceiverRecoveryWaiting || o.Phase == ReceiverRecoveryRetrying {
				mu.Lock()
				retries = append(retries, o)
				mu.Unlock()
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	starting := &relayv2.RelayError{Code: v2.ErrorStarting}
	config := receiverUnavailableConfig("busy", "restarting")
	config.Dial = func(_ context.Context, request relayv2.ReceiverConfig) (ReceiverConnection, error) {
		if request.RelayBaseURL == "busy" {
			busy.Add(1)
			return nil, &framechannel.BandwidthWaitError{Cause: context.DeadlineExceeded, RetryAfter: time.Second}
		}
		restarting.Add(1)
		return nil, starting
	}
	_, err = recovery.Join(t.Context(), config)
	if !errors.Is(err, ErrReceiverUnavailable) || !errors.Is(err, starting) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("join lost endpoint failures: %v", err)
	}
	if busy.Load() != 1 || restarting.Load() != 3 || clock.Now().Sub(start) != time.Second {
		t.Fatalf("busy=%d restarting=%d elapsed=%v", busy.Load(), restarting.Load(), clock.Now().Sub(start))
	}
	var sawBusy, sawRestarting bool
	for _, o := range retries {
		switch o.Endpoint {
		case "busy":
			sawBusy = true
			if _, ok := errors.AsType[*framechannel.BandwidthWaitError](o.Err); !ok || o.Phase != ReceiverRecoveryWaiting || o.Attempt != 1 {
				t.Fatalf("busy relay: %+v", o)
			}
		case "restarting":
			sawRestarting = true
			if o.Phase != ReceiverRecoveryRetrying || o.Err != starting {
				t.Fatalf("unrelated relay inherited pressure: %+v", o)
			}
		}
	}
	if !sawBusy || !sawRestarting {
		t.Fatalf("missing endpoint retry observations: %+v", retries)
	}

	// Neither a sibling's retries nor a replacement may restart the original wait.
	config.Receiver.Capability.Relays = []string{"busy"}
	config.Dial = func(context.Context, relayv2.ReceiverConfig) (ReceiverConnection, error) {
		busy.Add(1)
		return nil, &relayv2.RelayError{Code: v2.ErrorStopped}
	}
	_, err = recovery.Replace(t.Context(), config)
	if !errors.Is(err, ErrReceiverShareStopped) || busy.Load() != 2 || clock.Now().Sub(start) != receiverSlowRetryDelay {
		t.Fatalf("replacement=%v busy=%d elapsed=%s", err, busy.Load(), clock.Now().Sub(start))
	}
	stream.Close()
	var cooldowns []diagnostics.Value
	for record := range stream.Records() {
		if record.Name() == relayEligibilityEvent && record.Payload().Get("transition").Text() == "cooldown" {
			cooldowns = append(cooldowns, record.Payload())
		}
	}
	if len(cooldowns) != 1 || cooldowns[0].Get("wait_reason").Text() != "bandwidth" ||
		cooldowns[0].Get("delay_ms").Uint() != uint64(receiverSlowRetryDelay.Milliseconds()) {
		t.Fatalf("expected a single cooldown across retries: %+v", cooldowns)
	}
}

func TestReceiverBandwidthWaitHonorsEachDeadline(t *testing.T) {
	synctest.Test(t, runReceiverBandwidthWaitHonorsEachDeadline)
}

func runReceiverBandwidthWaitHonorsEachDeadline(t *testing.T) {
	clock := SystemClock{}
	recovery, err := NewReceiverRecovery(ReceiverRecoveryOptions{
		Clock: clock, Jitter: func(delay time.Duration) time.Duration { return delay },
	})
	if err != nil {
		t.Fatal(err)
	}
	const longerWait = 45 * time.Second
	start := clock.Now()
	var shortDials atomic.Int32
	config := receiverUnavailableConfig("long", "short")
	config.Dial = func(_ context.Context, request relayv2.ReceiverConfig) (ReceiverConnection, error) {
		delay := receiverSlowRetryDelay
		if request.RelayBaseURL == "long" {
			delay = longerWait
		}
		// The short route reports its first stop at 30s. Only once the long
		// route also stops at 45s may the receiver confirm that earlier report.
		if request.RelayBaseURL == "short" && shortDials.Add(1) == 3 {
			delay = longerWait
		}
		if elapsed := clock.Now().Sub(start); elapsed > 0 {
			if elapsed != delay {
				t.Errorf("relay %s retried after %s, want %s", request.RelayBaseURL, elapsed, delay)
			}
			return nil, &relayv2.RelayError{Code: v2.ErrorStopped}
		}
		return nil, &framechannel.BandwidthWaitError{Cause: context.DeadlineExceeded, RetryAfter: delay}
	}
	_, err = recovery.Replace(t.Context(), config)
	if !errors.Is(err, ErrReceiverShareStopped) || shortDials.Load() != 3 || clock.Now().Sub(start) != longerWait {
		t.Fatalf("replacement=%v elapsed=%v", err, clock.Now().Sub(start))
	}
}

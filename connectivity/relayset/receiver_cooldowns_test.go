package relayset

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/windshare/windshare/core/framechannel"
	v2 "github.com/windshare/windshare/relay/protocol/v2"
	"github.com/windshare/windshare/transport/relayv2"
)

func TestManualRetryRechecksOtherRoutesDuringCooldown(t *testing.T) {
	clock := &receiverFakeClock{now: time.Unix(1, 0)}
	options := ReceiverRecoveryOptions{Clock: clock, WaitTimeout: time.Second}
	previous, err := NewReceiverRecovery(options)
	if err != nil {
		t.Fatal(err)
	}
	stopped := &relayv2.RelayError{Code: v2.ErrorStopped}
	previous.recordFailure("busy", &relayv2.WebSocketDialError{StatusCode: 503, RetryAfter: 30 * time.Second})
	previous.recordFailure("stopped", stopped)
	previous.recordFailure("denied", &relayv2.RelayError{Code: v2.ErrorAccessDenied})
	config := receiverUnavailableConfig("busy", "stopped", "denied")
	options.Cooldowns = previous.Cooldowns(config)
	if delay := options.Cooldowns.RetryAfter(); delay != 0 {
		t.Fatalf("unrelated routes delayed by %v", delay)
	}
	retry, err := NewReceiverRecovery(options)
	if err != nil {
		t.Fatal(err)
	}
	var busy, denied, oldStop atomic.Int32
	config.Dial = func(_ context.Context, c relayv2.ReceiverConfig) (ReceiverConnection, error) {
		switch c.RelayBaseURL {
		case "busy":
			busy.Add(1)
		case "denied":
			denied.Add(1)
		case "stopped":
			oldStop.Add(1)
		}
		return nil, stopped
	}
	_, err = retry.Rejoin(t.Context(), config)
	if !errors.Is(err, ErrReceiverUnavailable) || errors.Is(err, ErrReceiverShareStopped) || busy.Load() != 0 || denied.Load() != 1 || oldStop.Load() != 1 {
		t.Fatalf("busy=%d denied=%d old stop=%d err=%v", busy.Load(), denied.Load(), oldStop.Load(), err)
	}
}

func TestReceiverCooldownAdviceRequiresCompleteCoverage(t *testing.T) {
	const busy, other = "wss://busy.example", "wss://other.example"
	clock := &receiverFakeClock{now: time.Unix(1, 0)}
	options := ReceiverRecoveryOptions{Clock: clock, Jitter: func(delay time.Duration) time.Duration { return delay }}
	recovery, err := NewReceiverRecovery(options)
	if err != nil {
		t.Fatal(err)
	}
	recovery.recordFailure(busy, &framechannel.BandwidthWaitError{RetryAfter: time.Second})
	config := receiverUnavailableConfig(busy)
	config.Discovery = func() ([]string, *PendingDiscovery) {
		return nil, &PendingDiscovery{Schedule: ScheduleDiscovery(time.Second)}
	}
	if delay := recovery.Cooldowns(config).RetryAfter(); delay != 0 {
		t.Fatalf("unresolved alias reported as cooling for %v", delay)
	}
	config.Discovery = func() ([]string, *PendingDiscovery) { return []string{other}, nil }
	if delay := recovery.Cooldowns(config).RetryAfter(); delay != 0 {
		t.Fatalf("new candidate reported as cooling for %v", delay)
	}
	const firstDeadline = 10 * time.Second
	recovery.recordFailure(other, &relayv2.RelayError{Code: v2.ErrorAdmission, RetryAfter: firstDeadline})
	options.Cooldowns = recovery.Cooldowns(config)
	if delay := options.Cooldowns.RetryAfter(); delay != firstDeadline {
		t.Fatalf("earliest wait=%v", delay)
	}
	if err := clock.Wait(t.Context(), firstDeadline, nil); err != nil {
		t.Fatal(err)
	}
	if delay := options.Cooldowns.RetryAfter(); delay != 0 {
		t.Fatalf("expired deadline still delays retry by %v", delay)
	}
	retry, err := NewReceiverRecovery(options)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := retry.begin(other); err != nil {
		t.Fatalf("ready route blocked: %v", err)
	}
	if _, err := retry.begin(busy); err == nil {
		t.Fatal("bandwidth cooldown lost")
	}
	if delay := retry.Cooldowns(receiverUnavailableConfig(busy)).RetryAfter(); delay != receiverSlowRetryDelay-firstDeadline {
		t.Fatalf("original bandwidth deadline was not preserved: %v", delay)
	}
}

package relayset

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"time"

	v2 "github.com/windshare/windshare/relay/protocol/v2"
	"github.com/windshare/windshare/transport/relayv2"
)

// At most 700 ms of local backoff for a burst. A long server cooldown
// (e.g. an exhausted daily budget) should not stall application shutdown.
const maxStopAttempts = 4

func (lifecycle *SenderLifecycle) stopRoute(ctx context.Context) error {
	// Every attempt uses a fresh challenge for the same revocation transaction.
	// Keep retries inside cleanupOnce so all callers see the same final result.
	config := relayv2.StopConfig{
		RelayBaseURL:     lifecycle.config.Candidate.PublicURL,
		ShareID:          lifecycle.config.Fresh.ShareID,
		ShareInstance:    lifecycle.config.Fresh.ShareInstance,
		PKHash:           lifecycle.config.Fresh.PKHash,
		StopID:           lifecycle.stopID,
		Dial:             lifecycle.controlDialOptions(),
		SenderPrivateKey: lifecycle.config.PrivateKey,
	}
	for attempt := 1; ; attempt++ {
		release, err := lifecycle.acquireControl(ctx, stopControl)
		if err != nil {
			return err
		}
		result, err := relayv2.Stop(ctx, config)
		release()
		if err == nil {
			if result == relayv2.StopAbsent {
				slog.DebugContext(ctx, "relay_cleanup_route_absent",
					"share_instance_id", config.ShareInstance, "stop_id", config.StopID)
			}
			return nil
		}
		if attempt >= maxStopAttempts || !stopCapacityRefusal(err) {
			return err
		}
		delay := max(senderRelayRetryInitial<<(attempt-1), relayv2.RetryAfter(err))
		if deadline, ok := ctx.Deadline(); delay > senderRelayRetryMaximum || (ok && time.Until(deadline) <= delay) {
			return err
		}
		slog.DebugContext(ctx, "relay_stop_capacity_retry",
			"share_instance_id", config.ShareInstance, "stop_id", config.StopID,
			"attempt", attempt, "delay", delay, "reason", err)
		if err := lifecycle.config.Clock.Wait(ctx, delay, nil); err != nil {
			return err
		}
	}
}

func stopCapacityRefusal(err error) bool {
	if upgrade, ok := errors.AsType[*relayv2.WebSocketDialError](err); ok {
		return upgrade.StatusCode == http.StatusServiceUnavailable || upgrade.StatusCode == http.StatusTooManyRequests
	}
	refusal, ok := errors.AsType[*relayv2.RelayError](err)
	return ok && refusal.Code == v2.ErrorAdmission
}

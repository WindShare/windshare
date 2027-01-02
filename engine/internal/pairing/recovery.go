package pairing

import (
	"context"
	"errors"
	"time"
)

const (
	initialRetry = 250 * time.Millisecond
	maxRetry     = 3 * time.Second
)

// Only an existing lease can recover. A disconnected socket or changed
// ticket warrants an immediate first attempt. Capacity pressure never does.
func recoveryDelay(cause error, backoff time.Duration) (time.Duration, bool) {
	switch {
	case errors.Is(cause, ErrUnavailable), errors.Is(cause, errTicketChanged):
		return backoff, true
	case errors.Is(cause, ErrBusy):
		delay := max(initialRetry, backoff)
		if busy, ok := errors.AsType[*busyUpgrade](cause); ok {
			delay = max(delay, busy.retryAfter)
		}
		return delay, true
	default:
		return 0, false
	}
}

func (s *sender) reconnect(ctx context.Context, interrupted error) (time.Duration, error) {
	delay, retry := recoveryDelay(interrupted, 0)
	if !retry {
		return 0, interrupted
	}
	s.local.Suspend()
	signedOut := s.signedOut()
	for backoff := initialRetry; ctx.Err() == nil; backoff = min(2*backoff, maxRetry) {
		s.disconnect()
		// The share cancels this generation at its earliest terminal deadline.
		// A longer Retry-After must never be shortened to squeeze in a dial.
		if delay > 0 {
			select {
			case <-ctx.Done():
				return 0, ctx.Err()
			case <-signedOut:
				return 0, ErrDenied
			case <-time.After(delay):
			}
		}
		ttl, err := s.resume(ctx)
		s.log("resume", err, ttl)
		delay, retry = recoveryDelay(err, backoff)
		if !retry {
			return ttl, err
		}
	}
	return 0, ctx.Err()
}

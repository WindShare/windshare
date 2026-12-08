package framechannel

import (
	"context"
	"errors"
	"time"
)

// CapacityPressure is optional transport evidence. Its bounded lifetime,
// explicit clearance, and independent heartbeat preserve failure detection
// while recovery backs off and resumes as soon as the relay clears pressure.
type CapacityPressure interface {
	CapacityWait() time.Duration
	CapacityCleared() bool
	CapacityClearance() <-chan struct{}
}

type BandwidthWaitError struct {
	Cause      error
	RetryAfter time.Duration
	Pressure   CapacityPressure
}

func (err *BandwidthWaitError) Error() string { return "relay bandwidth is busy: " + err.Cause.Error() }
func (err *BandwidthWaitError) Unwrap() error { return err.Cause }

// WithCapacityWait is called only at a progress/deadline boundary, never for
// authentication, protocol, EOF or explicit cancellation failures.
func WithCapacityWait(channel any, cause error) error {
	if cause == nil {
		return nil
	}
	if _, existing := errors.AsType[*BandwidthWaitError](cause); existing {
		return cause
	}
	if pressure, ok := Resolve[CapacityPressure](channel); ok {
		if delay := pressure.CapacityWait(); delay > 0 {
			return &BandwidthWaitError{Cause: cause, RetryAfter: delay, Pressure: pressure}
		}
	}
	return cause
}

func ClassifyDeadline(channel any, cause error) error {
	if errors.Is(cause, context.DeadlineExceeded) {
		return WithCapacityWait(channel, cause)
	}
	return cause
}

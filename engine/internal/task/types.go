// Package task owns one native operation's cancellation and durable completion.
package task

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/windshare/windshare/core/diagnostics"

	"github.com/windshare/windshare/core/observationstream"
)

type ID string

type State uint8

const (
	Running State = iota + 1
	Stopping
	Finished
)

type StopReason uint8

const (
	NoStop StopReason = iota
	Cancelled
	ShareStopped
	ApplicationClosed
	ShareIdleExpired
)

var (
	ErrCancelled         = errors.New("task cancelled")
	ErrUserCancelled     = fmt.Errorf("%w by user", context.Canceled)
	ErrShareStopped      = errors.New("share explicitly stopped")
	ErrApplicationClosed = errors.New("application closed")
	ErrShareIdleExpired  = errors.New("share expired after inactivity")
)

func (reason StopReason) cause() error {
	switch reason {
	case Cancelled:
		return ErrCancelled
	case ShareStopped:
		return ErrShareStopped
	case ShareIdleExpired:
		return ErrShareIdleExpired
	case ApplicationClosed:
		return ErrApplicationClosed
	default:
		return nil
	}
}

func Reason(ctx context.Context) StopReason {
	switch cause := context.Cause(ctx); {
	case errors.Is(cause, ErrShareStopped):
		return ShareStopped
	case errors.Is(cause, ErrShareIdleExpired):
		return ShareIdleExpired
	case errors.Is(cause, ErrApplicationClosed):
		return ApplicationClosed
	case cause != nil:
		return Cancelled
	default:
		return NoStop
	}
}

type Outcome uint8

const (
	OutcomeSuccess Outcome = iota + 1
	OutcomePartial
	OutcomePaused
	OutcomeCancelled
	OutcomeStopped
	OutcomeFailed
)

func (outcome Outcome) String() string {
	switch outcome {
	case OutcomeSuccess:
		return "success"
	case OutcomePartial:
		return "partial"
	case OutcomePaused:
		return "paused"
	case OutcomeCancelled:
		return "cancelled"
	case OutcomeStopped:
		return "stopped"
	case OutcomeFailed:
		return "failed"
	default:
		return ""
	}
}

type FailureClass uint8

const (
	FailureNone FailureClass = iota
	FailureLocal
	FailureNetwork
	FailureUsage
	FailureSourceDrift
)

func (class FailureClass) String() string {
	switch class {
	case FailureNone:
		return "none"
	case FailureLocal:
		return "local"
	case FailureNetwork:
		return "network"
	case FailureUsage:
		return "usage"
	case FailureSourceDrift:
		return "source_drift"
	default:
		return ""
	}
}

// Event admits concrete domain observations without importing presentation types.
// Receivers switch on the concrete workflow event; terminal wording is not an
// application fact.
type Event interface {
	EngineEvent()
}

type Observation struct {
	TaskID ID
	At     time.Time
	Event  Event
}

type Lifecycle struct {
	State      State
	StopReason StopReason
	// Settlement is populated only for Finished; lifecycle and outcome are independent.
	Settlement
}

func (Lifecycle) EngineEvent() {}

type Control struct {
	Diagnostics    diagnostics.Sink
	ID             ID
	Now            func() time.Time
	Random         io.Reader
	CleanupContext func() (context.Context, context.CancelFunc)
	Emit           func(Event) bool
	StateChanged   func()
	// Runner-initiated stops compete with caller cancellation and shutdown
	// for the same first accepted reason.
	Stop func(StopReason)
	// WhileRunning serializes a local decision with Stop and completion.
	// The callback must not block or call back into the task.
	WhileRunning func(decide func()) bool
}

// NotifyStateChanged follows publication of queryable workflow state. It is
// independent of detailed observations, whose bounded queue may drop records.
func (control Control) NotifyStateChanged() {
	if control.StateChanged != nil {
		control.StateChanged()
	}
}

type Completion[T any] struct {
	Settlement
	Value T
}

type Result[T any] struct {
	Completion[T]
	StopReason   StopReason
	StartedAt    time.Time
	FinishedAt   time.Time
	Observations observationstream.Completion
}

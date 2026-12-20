// Package framechannel defines the transport-neutral byte channel consumed by
// suite-02 protocol sessions.
package framechannel

import (
	"context"
	"errors"
	"strconv"
)

const MaxFrameSize = 64 * 1024

type ChannelState uint8

const (
	Connecting ChannelState = iota
	Open
	Closed
)

type Frame []byte

// SendDisposition describes whether a transport acquired ownership of a send
// before returning an error. Unclassified errors are deliberately treated as
// accepted: once ownership is uncertain, a protocol caller must not erase a
// potentially observed frame or retry it as though no transport saw it.
type SendDisposition uint8

const (
	SendAccepted SendDisposition = iota + 1
	SendRejected
	SendRetired
)

var (
	ErrSendRejected = errors.New("frame channel rejected send before transport acceptance")
	ErrSendRetired  = errors.New("frame channel retired before transport acceptance")
)

type sendFailure struct {
	disposition SendDisposition
	cause       error
}

func (failure *sendFailure) Error() string { return failure.cause.Error() }
func (failure *sendFailure) Unwrap() error { return failure.cause }

func (failure *sendFailure) Is(target error) bool {
	switch target {
	case ErrSendRejected:
		return failure.disposition == SendRejected
	case ErrSendRetired:
		return failure.disposition == SendRetired
	default:
		return false
	}
}

// RejectSend reports a local or caller-controlled rejection that either never
// reached transport ownership or was transactionally retracted before exposure.
// It is not evidence that the channel retired.
func RejectSend(cause error) error {
	return classifySendFailure(SendRejected, ErrSendRejected, cause)
}

// RetireSend reports that channel retirement won the transport admission race.
// Session owners may treat this exact disposition as natural lane completion;
// they must continue surfacing every accepted or unclassified delivery error.
func RetireSend(cause error) error {
	return classifySendFailure(SendRetired, ErrSendRetired, cause)
}

func classifySendFailure(disposition SendDisposition, fallback, cause error) error {
	if cause == nil {
		cause = fallback
	}
	observed := SendDispositionOf(cause)
	if observed == SendRejected || observed == SendRetired {
		return cause
	}
	return &sendFailure{disposition: disposition, cause: cause}
}

// SendDispositionOf returns the conservative ownership interpretation of err.
// A nil result means successful transport acceptance; a raw non-nil error is
// also accepted because the transport did not prove pre-acceptance rejection.
func SendDispositionOf(err error) SendDisposition {
	if failure, ok := errors.AsType[*sendFailure](err); ok {
		return failure.disposition
	}
	return SendAccepted
}

// Channel exposes only ordered frame delivery and lifecycle. Relay, WebRTC, and
// in-memory tests implement it without importing session or content semantics.
// Close can wait for an admitted terminal frame to reach Recv. Its sole reader
// must keep receiving through shutdown, even after it stops processing frames.
// Each Frame delivered by Recv transfers sole ownership of its backing slice to
// the receiver, so the receiver may mutate it in place (e.g., in-place AEAD
// open) and the transport must not read, write, or reuse that slice after
// delivery.
type Channel interface {
	Send(context.Context, Frame) error
	SendTerminal(context.Context, Frame) error
	Recv() <-chan Frame
	State() ChannelState
	Close() error
}

// ControlSender is an optional transport capability for non-terminal control
// frames that may borrow reserved transport send capacity without changing
// wire ordering or SendDisposition semantics.
type ControlSender interface {
	SendControl(context.Context, Frame) error
}

// Unwrapper exposes the wrapped channel for optional capability lookup.
// Only pure ownership or receive-handoff wrappers that do not intercept Send
// or SendControl may implement it; callers must never invoke core Channel
// methods (Send, SendTerminal, Recv, Close) on an unwrapped inner channel.
type Unwrapper interface {
	Unwrap() Channel
}

const maxCapabilityUnwrapDepth = 16

// Resolve walks optional channel ownership wrappers from outermost to innermost
// and returns the first channel implementing capability T.
func Resolve[T any](channel any) (T, bool) {
	var zero T
	current := channel
	for range maxCapabilityUnwrapDepth {
		if current == nil {
			return zero, false
		}
		if capability, ok := current.(T); ok {
			return capability, true
		}
		unwrapper, ok := current.(Unwrapper)
		if !ok {
			return zero, false
		}
		next := unwrapper.Unwrap()
		if next == nil {
			return zero, false
		}
		current = next
	}
	return zero, false
}

// DiagnosticName belongs to the source vocabulary; recorders accept new values.
func (value SendDisposition) DiagnosticName() string {
	switch value {
	case SendAccepted:
		return "accepted"
	case SendRejected:
		return "rejected"
	case SendRetired:
		return "retired"
	default:
		return "unknown_" + strconv.FormatUint(uint64(value), 10)
	}
}

// DiagnosticName belongs to the source vocabulary; recorders accept new values.
func (value ChannelState) DiagnosticName() string {
	switch value {
	case Connecting:
		return "connecting"
	case Open:
		return "open"
	case Closed:
		return "closed"
	default:
		return "unknown_" + strconv.FormatUint(uint64(value), 10)
	}
}

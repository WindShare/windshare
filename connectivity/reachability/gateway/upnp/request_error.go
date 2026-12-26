package upnp

import (
	"context"
	"errors"
	"io"
	"net"
	"syscall"
)

const descriptionOperation = "description"

// Both the HTTP error and its causes can quote a gateway-provided URL.
// Preserve typed queries, but keep the original chain out of diagnostic
// snapshots, which follow Unwrap and record each node's message.
type requestError struct {
	operation string
	cause     error
}

func (e *requestError) Is(target error) bool { return errors.Is(e.cause, target) }
func (e *requestError) As(target any) bool   { return errors.As(e.cause, target) }

func (e *requestError) Error() string {
	operation := "UPnP " + e.operation
	if op, ok := errors.AsType[*net.OpError](e.cause); ok {
		switch op.Op {
		case "dial", "read", "write":
			operation += " " + op.Op
		}
	}
	return operation + ": " + requestFailureReason(e.cause)
}

func requestFailureReason(err error) string {
	for _, cause := range [...]error{context.Canceled, context.DeadlineExceeded, io.EOF, io.ErrUnexpectedEOF, io.ErrClosedPipe, net.ErrClosed} {
		if errors.Is(err, cause) {
			return cause.Error()
		}
	}
	if errno, ok := errors.AsType[syscall.Errno](err); ok {
		return errno.Error()
	}
	if cause, ok := errors.AsType[net.Error](err); ok && cause.Timeout() {
		return "timeout"
	}
	return "HTTP request failed"
}

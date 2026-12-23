package share

import (
	"context"
	"errors"
	"reflect"

	"github.com/windshare/windshare/connectivity/relayset"
	"github.com/windshare/windshare/core/session/sendersession"
	"github.com/windshare/windshare/engine/internal/task"
)

// Shutdown may be the first observer of an accept failure. Discovery order
// cannot turn a runtime fault into a failure to release resources.
type shutdownResult struct {
	lateServeErr error
	terminalErr  error // session factory and relay worker, including bounded waits
	localErr     error // peer factory and prepared source
}

func settleShareLifecycle(ctx context.Context, class task.FailureClass, runErr error, shutdown shutdownResult) task.Settlement {
	if cause := context.Cause(ctx); cause != nil && interruptedBy(runErr, cause) {
		runErr = nil
	}
	// The accept loop borrows the resource context, which is cancelled
	// independently of the caller once relay recovery has been stopped.
	if late := shutdown.lateServeErr; late != nil && !interruptedBy(late, relayset.ErrStopped) {
		if runErr == nil {
			class, runErr = task.FailureNetwork, late
		} else {
			runErr = errors.Join(runErr, late)
		}
	}

	result := task.Settlement{
		Err:          runErr,
		CleanupError: errors.Join(shutdown.localErr, shutdown.terminalErr),
		CleanupClass: shutdown.cleanupClass(),
	}
	reason := task.Reason(ctx)
	switch {
	case runErr != nil:
		result.Outcome, result.FailureClass = task.OutcomeFailed, class
	case reason == task.ShareIdleExpired && shutdown.onlyRouteStopsFailed():
		// Expiration ends local service even if a relay cannot confirm STOP.
		// Keep that failure for diagnostics without asking the user to retry.
		result.Outcome = task.OutcomeStopped
	case result.CleanupError != nil:
		result.Outcome, result.FailureClass = task.OutcomeFailed, result.CleanupClass
	case reason == task.Cancelled || reason == task.ApplicationClosed:
		result.Outcome = task.OutcomeCancelled
	default:
		result.Outcome = task.OutcomeStopped
	}
	return result
}

func (s shutdownResult) cleanupClass() task.FailureClass {
	_, closeFailed := errors.AsType[*relayset.ConnectionCloseError](s.terminalErr)
	switch {
	case s.localErr != nil || closeFailed || errors.Is(s.terminalErr, sendersession.ErrSessionCleanup):
		return task.FailureLocal
	case s.terminalErr != nil:
		return task.FailureNetwork
	default:
		return task.FailureNone
	}
}

// A network classification alone also covers wait timeouts and unknown
// terminal failures. Only a positive match on every branch proves revocation
// was the sole failure, even when several endpoints stopped concurrently.
func (s shutdownResult) onlyRouteStopsFailed() bool {
	return s.cleanupClass() == task.FailureNetwork && everyBranchMatches(s.terminalErr, func(err error) bool {
		_, ok := err.(*relayset.RouteStopError) //nolint:errorlint // errors.As would accept a single matching sibling.
		return ok
	})
}

// Both the factory and the share join the same relay worker. A timed-out wait
// can contribute its own error alongside the worker's eventual result.
func joinTerminalResult(wait, final error) error {
	if wait == nil {
		return final
	}
	if final == nil || containsTerminalResult(wait, final) {
		return wait
	}
	return errors.Join(wait, final)
}

func containsTerminalResult(err, final error) bool {
	if sameError(err, final) {
		return true
	}
	// Only aggregates forward worker results. A wrapped cause such as a
	// deadline shared by two operations does not identify the same result.
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		for _, child := range joined.Unwrap() {
			if child != nil && containsTerminalResult(child, final) {
				return true
			}
		}
	}
	return false
}

func interruptedBy(err, cause error) bool {
	return everyBranchMatches(err, func(candidate error) bool {
		// A caller can supply a wrapped or joined cause. Its individual
		// failures still need to be accounted for before accepting a stop.
		return sameError(candidate, context.Canceled) || (sameError(candidate, cause) && errors.Unwrap(candidate) == nil)
	})
}

func sameError(a, b error) bool {
	// An arbitrary failure can advertise cancellation through Is. Only exact
	// comparable identity proves the caller owns this cause.
	left, right := reflect.ValueOf(a), reflect.ValueOf(b)
	return left.Type() == right.Type() && left.Comparable() && left.Equal(right)
}

func everyBranchMatches(err error, matches func(error) bool) bool {
	if err == nil {
		return false
	}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		found := false
		for _, child := range joined.Unwrap() {
			if child == nil {
				continue
			}
			found = true
			if !everyBranchMatches(child, matches) {
				return false
			}
		}
		return found
	}
	return matches(err) || everyBranchMatches(errors.Unwrap(err), matches)
}

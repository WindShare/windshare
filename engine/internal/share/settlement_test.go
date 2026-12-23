package share

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/windshare/windshare/connectivity/relayset"
	"github.com/windshare/windshare/core/session/sendersession"
	"github.com/windshare/windshare/engine/internal/task"
)

func TestShareInterruptionRequiresEveryCauseToBeBenign(t *testing.T) {
	ctx, stop := context.WithCancelCause(t.Context())
	stop(task.ErrShareStopped)
	failure := errors.New("accept failed")
	for _, tc := range []struct {
		name            string
		run, late, want error
	}{
		{"interrupted", errors.Join(task.ErrShareStopped, fmt.Errorf("wait: %w", context.Canceled)), nil, nil},
		{"already ended", task.ErrShareStopped, nil, nil},
		{"stopped during join", task.ErrShareStopped, errors.Join(
			fmt.Errorf("accept: %w", context.Canceled), fmt.Errorf("route: %w", relayset.ErrStopped)), nil},
		{"runtime failure", failure, nil, failure},
		{"late runtime failure", task.ErrShareStopped, failure, failure},
		{"mixed runtime", errors.Join(context.Canceled, failure), nil, failure},
		{"mixed during join", task.ErrShareStopped, errors.Join(relayset.ErrStopped, failure), failure},
		{"advertised cancellation", advertisedShareCancellation{}, nil, advertisedShareCancellation{}},
		{"advertised during join", task.ErrShareStopped, advertisedShareCancellation{}, advertisedShareCancellation{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := settleShareLifecycle(ctx, task.FailureNetwork, tc.run, shutdownResult{lateServeErr: tc.late})
			if !got.Valid() || got.CleanupError != nil {
				t.Fatalf("runtime fault leaked into cleanup: %+v", got)
			}
			if tc.want == nil {
				if got.Outcome != task.OutcomeStopped {
					t.Fatalf("interruption = %+v", got)
				}
			} else if got.Outcome != task.OutcomeFailed || got.FailureClass != task.FailureNetwork || !errors.Is(got.Err, tc.want) {
				t.Fatalf("runtime failure lost: %+v", got)
			}
		})
	}
	for _, err := range []error{context.Canceled, relayset.ErrStopped} {
		got := settleShareLifecycle(t.Context(), task.FailureNetwork, err, shutdownResult{})
		if got.Outcome != task.OutcomeFailed || !errors.Is(got.Err, err) {
			t.Fatalf("spontaneous interruption treated as caller stop: %+v", got)
		}
	}
}

func TestShareShutdownDistinguishesRevocationFromOtherTerminalFailures(t *testing.T) {
	remote := &relayset.RouteStopError{Cause: context.Canceled}
	closeErr := &relayset.ConnectionCloseError{Cause: context.Canceled}
	other := errors.New("terminal transport failed")
	for _, tc := range []struct {
		name            string
		terminal, local error
		class           task.FailureClass
		onlyStops       bool
	}{
		{"one route", remote, nil, task.FailureNetwork, true},
		{"multiple routes", errors.Join(remote, fmt.Errorf("backup: %w", &relayset.RouteStopError{Cause: other})), nil, task.FailureNetwork, true},
		{"wait timeout", context.DeadlineExceeded, nil, task.FailureNetwork, false},
		{"wait and route", errors.Join(context.DeadlineExceeded, remote), nil, task.FailureNetwork, false},
		{"durable cancellation", context.Canceled, nil, task.FailureNetwork, false},
		{"unknown terminal", errors.Join(remote, other), nil, task.FailureNetwork, false},
		{"connection close", closeErr, nil, task.FailureLocal, false},
		{"local close wraps a stop", &relayset.ConnectionCloseError{Cause: remote}, nil, task.FailureLocal, false},
		{"mixed endpoints", errors.Join(remote, fmt.Errorf("backup: %w", closeErr)), nil, task.FailureLocal, false},
		{"session cleanup", errors.Join(sendersession.ErrSessionCleanup, remote), nil, task.FailureLocal, false},
		{"source close", remote, other, task.FailureLocal, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			shutdown := shutdownResult{terminalErr: tc.terminal, localErr: tc.local}
			if shutdown.onlyRouteStopsFailed() != tc.onlyStops {
				t.Fatalf("wrong revocation classification for %+v", shutdown)
			}
			for _, cause := range []error{task.ErrShareStopped, task.ErrCancelled, task.ErrApplicationClosed, task.ErrShareIdleExpired} {
				ctx, stop := context.WithCancelCause(t.Context())
				stop(cause)
				got := settleShareLifecycle(ctx, task.FailureNone, cause, shutdown)
				wantOutcome, wantClass := task.OutcomeFailed, tc.class
				if errors.Is(cause, task.ErrShareIdleExpired) && tc.onlyStops {
					wantOutcome, wantClass = task.OutcomeStopped, task.FailureNone
				}
				if !got.Valid() || got.Outcome != wantOutcome || got.Err != nil ||
					got.FailureClass != wantClass || got.CleanupClass != tc.class ||
					!errors.Is(got.CleanupError, tc.terminal) || (tc.local != nil && !errors.Is(got.CleanupError, tc.local)) {
					t.Fatalf("stop cause %v, settlement %+v", cause, got)
				}
			}
		})
	}
}

func TestIdleExpirationPreservesRuntimeFailureAlongsideRouteStop(t *testing.T) {
	ctx, stop := context.WithCancelCause(t.Context())
	stop(task.ErrShareIdleExpired)
	remote := &relayset.RouteStopError{Cause: context.DeadlineExceeded}
	fault := errors.New("accept failed")
	for _, late := range []bool{false, true} {
		runErr, shutdown := fault, shutdownResult{terminalErr: remote}
		if late {
			runErr, shutdown.lateServeErr = context.Canceled, fault
		}
		got := settleShareLifecycle(ctx, task.FailureNetwork, runErr, shutdown)
		if !got.Valid() || got.Outcome != task.OutcomeFailed || got.FailureClass != task.FailureNetwork ||
			!errors.Is(got.Err, fault) || !errors.Is(got.CleanupError, remote) {
			t.Fatalf("runtime failure lost (late=%v): %+v", late, got)
		}
	}
}

func TestShareJoinedCallerCauseCannotHideRuntimeFailure(t *testing.T) {
	failure := errors.New("registration failed")
	cause := errors.Join(context.Canceled, failure)
	for _, err := range []error{cause, fmt.Errorf("wait: %w", cause)} {
		ctx, cancel := context.WithCancelCause(t.Context())
		cancel(err)
		got := settleShareLifecycle(ctx, task.FailureNetwork, err, shutdownResult{})
		if !got.Valid() || got.Outcome != task.OutcomeFailed || !errors.Is(got.Err, failure) {
			t.Fatalf("joined caller cause hid the failure: %+v", got)
		}
	}
}

func TestTerminalJoinPreservesIndependentWaitWithSameCause(t *testing.T) {
	remote := &relayset.RouteStopError{Cause: context.DeadlineExceeded}
	joined := joinTerminalResult(remote, context.DeadlineExceeded)
	if !errors.Is(joined, remote) || (shutdownResult{terminalErr: joined}).onlyRouteStopsFailed() {
		t.Fatalf("shared deadline hid an independent wait failure: %v", joined)
	}
}

type advertisedShareCancellation struct{}

func (advertisedShareCancellation) Error() string { return "advertised cancellation" }
func (advertisedShareCancellation) Is(target error) bool {
	return target == context.Canceled
}

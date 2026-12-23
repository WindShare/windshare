package engine

import (
	"context"
	"errors"
	"testing"

	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/engine/internal/receive"
	"github.com/windshare/windshare/engine/internal/task"
)

type unknownDiagnostic struct{}

func (unknownDiagnostic) EngineEvent() {}

// A failed optional path and an unrecognized event are not task outcomes.
// Both must never disturb the workflow's authoritative settlement.
func TestDiagnosticFailuresPreserveSuccessfulApplicationSettlement(t *testing.T) {
	application := newTestEngine(t, Config{ObservationCapacity: 16})
	pathCause := errors.New("optional peer path failed")
	current, err := startWorkflow(application, t.Context(), "receive", diagnostics.Sink{},
		func(_ context.Context, control task.Control) task.Completion[int] {
			control.Emit(receive.Warning{Code: receive.FailurePeerNegotiation, Cause: pathCause})
			control.Emit(unknownDiagnostic{})
			return task.Completion[int]{Value: 42, Outcome: task.OutcomeSuccess}
		})
	if err != nil {
		t.Fatal(err)
	}
	result, err := current.Wait(t.Context())
	if err != nil || result.Outcome != OutcomeSuccess || result.Err != nil || result.Value != 42 {
		t.Fatalf("diagnostic changed settlement: %+v, %v", result, err)
	}
	warnings, finished := 0, 0
	for envelope := range current.Observations() {
		if envelope.TaskID != current.ID() || envelope.At.IsZero() {
			t.Fatalf("lost correlation: %+v", envelope)
		}
		source, ok := envelope.Event.(diagnostics.Source)
		if !ok || !source.DiagnosticRecord().Valid() {
			t.Fatalf("unserializable workflow event: %T", envelope.Event)
		}
		switch event := envelope.Event.(type) {
		case Warning:
			warnings++
			if event.Failure.Code != FailureDirectUnavailable {
				t.Fatalf("path failure lost its meaning: %+v", event)
			}
		case TaskLifecycle:
			if event.Stage == "task_settled" {
				finished++
				if event.Outcome != "success" || event.Failure != nil {
					t.Fatalf("Wait and lifecycle disagree: %+v", event)
				}
			}
		}
	}
	if warnings != 1 || finished != 1 {
		t.Fatalf("warning/settlement=%d/%d", warnings, finished)
	}
}

func TestWorkflowIdleStopPreservesReasonThroughShutdownAndDiagnostics(t *testing.T) {
	application := newTestEngine(t, Config{ObservationCapacity: 4})
	stopped, release := make(chan struct{}), make(chan struct{})
	current, err := startWorkflow(application, t.Context(), "share", diagnostics.Sink{},
		func(ctx context.Context, control task.Control) task.Completion[ShareResult] {
			control.Stop(task.ShareIdleExpired)
			close(stopped)
			<-release
			if task.Reason(ctx) != task.ShareIdleExpired || !errors.Is(context.Cause(ctx), task.ErrShareIdleExpired) {
				t.Errorf("runner stop cause = %v", context.Cause(ctx))
			}
			return task.Completion[ShareResult]{Outcome: task.OutcomeStopped}
		})
	if err != nil {
		t.Fatal(err)
	}
	<-stopped
	share := &ShareTask{Task: current}
	share.StopShare()
	share.StopForShutdown()
	close(release)
	result, err := current.Wait(t.Context())
	if err != nil || result.StopReason != ShareIdleExpired || result.Outcome != OutcomeStopped {
		t.Fatalf("result = %+v, err = %v", result, err)
	}
	if f, ok := DescribeFailure(task.ErrShareIdleExpired); !ok || f.Code != FailureCanceled {
		t.Fatalf("stop cause classified as %+v", f)
	}
	for _, stage := range []string{"task_started", "task_stopping", "task_settled"} {
		event, ok := (<-current.Observations()).Event.(TaskLifecycle)
		if !ok || event.Stage != stage || event.Failure != nil {
			t.Fatalf("expected %s, got %+v", stage, event)
		}
		if stage != "task_started" && event.DiagnosticRecord().Payload().Get("stop_reason").Text() != "share_idle_expired" {
			t.Fatalf("missing idle stop reason: %+v", event)
		}
	}
}

func TestTaskLifecycleProjectsOrthogonalPrimaryAndCleanupFailures(t *testing.T) {
	localCleanup := context.DeadlineExceeded
	networkErr := receive.ErrSessionUnavailable

	cases := []struct {
		name             string
		settlement       task.Settlement
		wantOutcome      string
		wantFailureClass string
		wantFailureCode  FailureCode
		wantCleanupCode  FailureCode
		wantCloseErr     error
	}{
		{
			name: "pure local cleanup failure",
			settlement: task.Settlement{
				Outcome:      task.OutcomeFailed,
				FailureClass: task.FailureLocal,
				CleanupError: localCleanup,
				CleanupClass: task.FailureLocal,
			},
			wantOutcome:      "failed",
			wantFailureClass: "local",
			wantCleanupCode:  FailureDeadline,
			wantCloseErr:     localCleanup,
		},
		{
			name: "pure network cleanup failure",
			settlement: task.Settlement{
				Outcome:      task.OutcomeFailed,
				FailureClass: task.FailureNetwork,
				CleanupError: networkErr,
				CleanupClass: task.FailureNetwork,
			},
			wantOutcome:      "failed",
			wantFailureClass: "network",
			wantCleanupCode:  FailureSessionFailed,
		},
		{
			name: "dual primary and cleanup failures remain distinct",
			settlement: task.Settlement{
				Outcome:      task.OutcomeFailed,
				FailureClass: task.FailureNetwork,
				Err:          networkErr,
				CleanupError: localCleanup,
				CleanupClass: task.FailureLocal,
			},
			wantOutcome:      "failed",
			wantFailureClass: "network",
			wantFailureCode:  FailureSessionFailed,
			wantCleanupCode:  FailureDeadline,
			wantCloseErr:     localCleanup,
		},
		{
			name: "success carries orthogonal cleanup failure without primary failure",
			settlement: task.Settlement{
				Outcome:      task.OutcomeSuccess,
				CleanupError: localCleanup,
				CleanupClass: task.FailureLocal,
			},
			wantOutcome:      "success",
			wantFailureClass: "none",
			wantCleanupCode:  FailureDeadline,
			wantCloseErr:     localCleanup,
		},
		{
			name: "stopped carries orthogonal cleanup failure without primary failure",
			settlement: task.Settlement{
				Outcome:      task.OutcomeStopped,
				CleanupError: localCleanup,
				CleanupClass: task.FailureLocal,
			},
			wantOutcome:      "stopped",
			wantFailureClass: "none",
			wantCleanupCode:  FailureDeadline,
			wantCloseErr:     localCleanup,
		},
		{
			name: "cancelled without cause carries orthogonal cleanup failure without primary failure",
			settlement: task.Settlement{
				Outcome:      task.OutcomeCancelled,
				CleanupError: localCleanup,
				CleanupClass: task.FailureLocal,
			},
			wantOutcome:      "cancelled",
			wantFailureClass: "none",
			wantCleanupCode:  FailureDeadline,
			wantCloseErr:     localCleanup,
		},
		{
			name: "cancelled with cause omits primary failure while retaining cleanup failure",
			settlement: task.Settlement{
				Outcome:      task.OutcomeCancelled,
				Err:          context.Canceled,
				CleanupError: localCleanup,
				CleanupClass: task.FailureLocal,
			},
			wantOutcome:      "cancelled",
			wantFailureClass: "none",
			wantCleanupCode:  FailureDeadline,
			wantCloseErr:     localCleanup,
		},
		{
			name: "paused preserves primary failure alongside orthogonal cleanup failure",
			settlement: task.Settlement{
				Outcome:      task.OutcomePaused,
				FailureClass: task.FailureNetwork,
				Err:          networkErr,
				CleanupError: localCleanup,
				CleanupClass: task.FailureLocal,
			},
			wantOutcome:      "paused",
			wantFailureClass: "network",
			wantFailureCode:  FailureSessionFailed,
			wantCleanupCode:  FailureDeadline,
			wantCloseErr:     localCleanup,
		},
		{
			name: "partial preserves primary failure alongside orthogonal cleanup failure",
			settlement: task.Settlement{
				Outcome:      task.OutcomePartial,
				FailureClass: task.FailureNetwork,
				Err:          networkErr,
				CleanupError: localCleanup,
				CleanupClass: task.FailureLocal,
			},
			wantOutcome:      "partial",
			wantFailureClass: "network",
			wantFailureCode:  FailureSessionFailed,
			wantCleanupCode:  FailureDeadline,
			wantCloseErr:     localCleanup,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			application, err := New(Config{ObservationCapacity: 16})
			if err != nil {
				t.Fatal(err)
			}
			var taskID TaskID
			t.Cleanup(func() {
				closeErr := application.Close(context.Background())
				if tc.wantCloseErr == nil {
					if closeErr != nil {
						t.Errorf("unexpected engine close error: %v", closeErr)
					}
				} else if !errors.Is(closeErr, tc.wantCloseErr) || !IsOnlyTaskCleanupError(closeErr, taskID) {
					t.Errorf("engine close error = %v, want pure TaskCleanupError(%s) wrapping %v", closeErr, taskID, tc.wantCloseErr)
				}
			})
			current, err := startWorkflow(application, t.Context(), "receive", diagnostics.Sink{},
				func(_ context.Context, _ task.Control) task.Completion[int] {
					return task.Completion[int]{Settlement: tc.settlement}
				})
			if err != nil {
				t.Fatal(err)
			}
			taskID = current.ID()
			result, err := current.Wait(t.Context())
			if err != nil || result.Settlement != tc.settlement || !result.Settlement.Valid() {
				t.Fatalf("settlement = %+v, wait err = %v", result.Settlement, err)
			}
			settledCount := 0
			for envelope := range current.Observations() {
				event, ok := envelope.Event.(TaskLifecycle)
				if !ok || event.Stage != "task_settled" {
					continue
				}
				settledCount++
				if event.Outcome != tc.wantOutcome || event.FailureClass != tc.wantFailureClass {
					t.Fatalf("lifecycle = %+v, want %s/%s", event, tc.wantOutcome, tc.wantFailureClass)
				}
				if tc.wantFailureCode == "" {
					if event.Failure != nil {
						t.Fatalf("unexpected primary Failure emitted: %+v", event)
					}
				} else if event.Failure == nil || event.Failure.Code != tc.wantFailureCode {
					t.Fatalf("Failure = %+v, want %q", event.Failure, tc.wantFailureCode)
				}
				if event.CleanupFailure == nil || event.CleanupFailure.Code != tc.wantCleanupCode {
					t.Fatalf("CleanupFailure = %+v, want %q", event.CleanupFailure, tc.wantCleanupCode)
				}
				rec := event.DiagnosticRecord()
				if !rec.Valid() {
					t.Fatalf("invalid diagnostic record: %+v", rec)
				}
				if tc.wantFailureCode == "" && rec.Payload().Get("failure").Present() {
					t.Fatalf("diagnostic emitted unexpected failure field: %+v", rec.Payload())
				}
				if !rec.Payload().Get("cleanup_failure").Present() {
					t.Fatalf("missing cleanup_failure in diagnostic payload: %+v", rec.Payload())
				}
			}
			if settledCount != 1 {
				t.Fatalf("settled lifecycle count = %d, want 1", settledCount)
			}
		})
	}
}

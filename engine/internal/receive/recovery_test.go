package receive

import (
	"context"
	"errors"
	"github.com/windshare/windshare/core/transfer/receivecontract"
	"testing"

	"github.com/windshare/windshare/core/link"
	"github.com/windshare/windshare/core/transfer/ordinaryoutput"
	"github.com/windshare/windshare/engine/internal/task"
	"github.com/windshare/windshare/engine/output"
)

type retainedAttemptAuthority struct {
	getOutputAuthority
	closes            int
	discards          int
	discardErr        error
	discardRetirement *output.OperationRetirement
	closeErr          error
	busy              bool
	retirement        output.OperationRetirement
}

func (authority *retainedAttemptAuthority) Close() error {
	authority.closes++
	return authority.closeErr
}
func (authority *retainedAttemptAuthority) Idle() bool {
	return authority.closes == 0 && !authority.busy && authority.retirement == output.OperationRetained
}
func (authority *retainedAttemptAuthority) Retirement() output.OperationRetirement {
	return authority.retirement
}
func (authority *retainedAttemptAuthority) Discard(context.Context) error {
	authority.discards++
	switch {
	case authority.discardRetirement != nil:
		authority.retirement = *authority.discardRetirement
	case authority.discardErr != nil:
		authority.retirement = output.OperationCleanupPending
	default:
		authority.retirement = output.OperationRetired
	}
	return authority.discardErr
}
func (authority *retainedAttemptAuthority) NameAdjustments() output.NameAdjustmentSummary {
	return output.NameAdjustmentSummary{}
}

func TestReceiveAttemptLifetimeKeepsOneOperationUntilDecision(t *testing.T) {
	for _, test := range []struct {
		name       string
		action     RecoveryAction
		cancel     bool
		unattended bool
		attempts   int
		outcome    ProgressRetention
		discarded  int
	}{
		{"retry", RecoveryRetry, false, false, 2, RetentionNone, 0},
		{"discard", RecoveryDiscard, false, false, 1, RetentionDiscarded, 1},
		{"exit", RecoveryExit, false, false, 1, RetentionCheckpoints, 0},
		{"cancel", RecoveryRetry, true, false, 1, RetentionCheckpoints, 0},
		{"unattended", RecoveryRetry, false, true, 1, RetentionCheckpoints, 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			selection := getReopenSelection(t, true, nil)
			decision, err := ordinaryoutput.NewSyntheticSelectionShape(ordinaryoutput.ShapeFallbackMultipleRoots)
			if err != nil {
				t.Fatal(err)
			}
			events := []string{}
			source := &layoutRecordingGetOutputAuthority{selection: selection, events: &events}
			admission, err := resolveGetOutputOperation(context.Background(), source, &fixedGetShapeResolver{decision: decision, events: &events}, selection, OutputCreateOrResume, receivecontract.OperationID{})
			if err != nil {
				t.Fatal(err)
			}
			authority := &retainedAttemptAuthority{}
			operation := admission.operation
			operation.Control = authority
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			attempts, decisions := 0, 0
			request := Request{Capability: link.Link{Suite: link.SuiteSenderAuthenticated}, Connectivity: ConnectivityRelayOnly, OnPause: func(_ context.Context, pause Pause) (RecoveryAction, error) {
				decisions++
				if authority.closes != 0 || pause.Operation != operation.Intent.OperationID() || !pause.Allows(test.action) {
					t.Fatal("decision lost retained authority")
				}
				return test.action, nil
			}}
			if test.unattended {
				request.OnPause = nil
			}
			result := runOperation(ctx, request, Dependencies{}, func(_ context.Context, _ preparedRequest, _ Dependencies, retained *getOutputPreparation) task.Completion[Result] {
				attempts++
				if attempts == 1 {
					*retained = getOutputPreparation{authority: authority, operation: &operation}
					if test.cancel {
						cancel()
					}
					return settlePreparationFailure(stepLocalFailure, Failure{}, nil, nil)
				}
				if retained.operation != &operation || authority.closes != 0 {
					t.Fatal("retry replaced or released output authority")
				}
				return task.Completion[Result]{Outcome: task.OutcomeSuccess}
			})
			if attempts != test.attempts || result.Value.Recovery.Retention != test.outcome || authority.closes != 1 || authority.discards != test.discarded {
				t.Fatalf("attempts=%d recovery=%v close=%d discard=%d", attempts, result.Value.Recovery, authority.closes, authority.discards)
			}
			if (test.cancel || test.unattended) && decisions != 0 {
				t.Fatal("unattended or canceled receive requested input")
			}
			if len(events) != 3 {
				t.Fatalf("operation reserved more than once: %v", events)
			}
		})
	}
}

func TestExplicitResumeNeverCreatesMissingOperation(t *testing.T) {
	selection := getReopenSelection(t, true, nil)
	events := []string{}
	authority := &layoutRecordingGetOutputAuthority{selection: selection, events: &events}
	resolver := &fixedGetShapeResolver{}
	_, err := resolveGetOutputOperation(context.Background(), authority, resolver, selection, OutputResumeExisting, receivecontract.OperationID{})
	if !errors.Is(err, ErrRetainedOutputMissing) || resolver.calls != 0 || len(events) != 1 {
		t.Fatalf("missing resume: %v events=%v shape=%d", err, events, resolver.calls)
	}
	observation, _ := newTestObservation(t)
	step := reportGetOutputAdmissionFailure(observation, err)
	completed := settlePreparationFailure(step, observation.failureSnapshot(), nil, nil)
	failure, ok := errors.AsType[Failure](completed.Err)
	if !ok || failure.Code != FailureRetainedOutputMissing || completed.FailureClass != task.FailureLocal || !errors.Is(completed.Err, ErrRetainedOutputMissing) {
		t.Fatalf("resume admission lost its refusal reason: %+v", completed)
	}
}

var _ output.OperationControl = (*retainedAttemptAuthority)(nil)

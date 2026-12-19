package receive

import (
	"context"
	"errors"
	"testing"

	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/link"
	"github.com/windshare/windshare/core/transfer"
	transferfault "github.com/windshare/windshare/core/transfer/fault"
	"github.com/windshare/windshare/core/transfer/ordinaryoutput"
	"github.com/windshare/windshare/core/transfer/receivecontract"
	"github.com/windshare/windshare/engine/internal/task"
	"github.com/windshare/windshare/engine/output"
)

type retainedAttemptAuthority struct {
	getOutputAuthority
	closes            int
	discards          int
	retires           int
	discardErr        error
	discardRetirement *output.OperationRetirement
	closeErr          error
	busy              bool
	retirement        output.OperationRetirement
}

func (authority *retainedAttemptAuthority) DiscardMatching(context.Context, transfer.RecoveryMatch, func(transfer.CheckpointDiscard)) error {
	return nil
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
func (authority *retainedAttemptAuthority) applyRetirement() error {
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
func (authority *retainedAttemptAuthority) Discard(context.Context) error {
	authority.discards++
	return authority.applyRetirement()
}
func (authority *retainedAttemptAuthority) Retire(context.Context) error {
	authority.retires++
	return authority.applyRetirement()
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
			result := runOperation(ctx, request, Dependencies{}, func(_ context.Context, _ preparedRequest, _ Dependencies, retained *getOutputPreparation) attemptOutcome {
				attempts++
				if attempts == 1 {
					*retained = getOutputPreparation{authority: authority, operation: &operation}
					if test.cancel {
						cancel()
					}
					return preparationAttemptOutcome(preparationOutcome{step: stepLocalFailure})
				}
				if retained.operation != &operation || authority.closes != 0 {
					t.Fatal("retry replaced or released output authority")
				}
				return transferAttemptOutcome(SettlementInput{Result: successfulJobResult(t)})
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
	step := reportGetOutputAdmissionFailure(observation, "", err)
	completed := settlePreparationFailure(step, observation.failureSnapshot(), nil, cleanupErrors{})
	failure, ok := errors.AsType[Failure](completed.Err)
	if !ok || failure.Code != FailureRetainedOutputMissing || completed.FailureClass != task.FailureLocal || !errors.Is(completed.Err, ErrRetainedOutputMissing) {
		t.Fatalf("resume admission lost its refusal reason: %+v", completed)
	}
}

func TestRecoveryEnumStringRepresentations(t *testing.T) {
	for _, tc := range []struct {
		action RecoveryAction
		want   string
	}{
		{0, ""},
		{RecoveryExit, "exit"},
		{RecoveryRetry, "retry"},
		{RecoveryDiscard, "discard"},
		{RecoveryAction(99), ""},
	} {
		if got := tc.action.String(); got != tc.want {
			t.Fatalf("RecoveryAction(%d).String() = %q, want %q", tc.action, got, tc.want)
		}
	}
	for _, tc := range []struct {
		reason RecoveryReason
		want   string
	}{
		{0, "unclassified"},
		{RecoveryTransferCompleted, "transfer_completed"},
		{RecoveryTransferFailure, "transfer_failure"},
		{RecoveryCollision, "collision"},
		{RecoveryOwnershipUnknown, "ownership_unknown"},
		{RecoveryCheckpointRevisionConflict, "checkpoint_revision_conflict"},
		{RecoverySelectionMissing, "selection_missing"},
		{RecoverySourceOmitted, "source_omitted"},
		{RecoveryInvalidRequest, "invalid_request"},
		{RecoveryOutputAttention, "output_attention"},
		{RecoveryContractFailure, "contract_failure"},
		{RecoveryReason(99), ""},
	} {
		if got := tc.reason.String(); got != tc.want {
			t.Fatalf("RecoveryReason(%d).String() = %q, want %q", tc.reason, got, tc.want)
		}
	}
}

func TestRecoveryDiagnosticsEmitReadableEnumText(t *testing.T) {
	runWithRecords := func(
		t *testing.T,
		configureAuthority func(*retainedAttemptAuthority),
		onPause func(context.Context, Pause) (RecoveryAction, error),
		attempt attemptRunner,
	) []diagnostics.Record {
		t.Helper()
		prepared, authority := recoveryTestPreparation(t)
		if configureAuthority != nil {
			configureAuthority(authority)
		}
		stream, err := diagnostics.NewStream(16, nil)
		if err != nil {
			t.Fatal(err)
		}
		runOperation(t.Context(), Request{
			Capability:   link.Link{Suite: link.SuiteSenderAuthenticated},
			Connectivity: ConnectivityRelayOnly,
			Diagnostics:  stream.Sink(),
			OnPause:      onPause,
		}, Dependencies{}, func(ctx context.Context, input preparedRequest, deps Dependencies, retained *getOutputPreparation) attemptOutcome {
			*retained = prepared
			return attempt(ctx, input, deps, retained)
		})
		stream.Close()
		var records []diagnostics.Record
		for rec := range stream.Records() {
			records = append(records, rec)
		}
		return records
	}

	t.Run("evaluated and decision events emit readable text tokens", func(t *testing.T) {
		records := runWithRecords(t, nil, func(context.Context, Pause) (RecoveryAction, error) {
			return RecoveryExit, nil
		}, func(context.Context, preparedRequest, Dependencies, *getOutputPreparation) attemptOutcome {
			return preparationAttemptOutcome(preparationOutcome{step: stepNetworkFailure, failure: Failure{Cause: errors.New("connection lost")}})
		})
		evaluated, ok := findDiagnosticRecord(records, "receive.output_recovery_evaluated")
		if !ok ||
			evaluated.Payload().Get("share_instance_id").Text() == "" ||
			evaluated.Payload().Get("outcome").Text() != "failed" ||
			evaluated.Payload().Get("failure_class").Text() != "network" ||
			evaluated.Payload().Get("reason").Text() != "transfer_failure" ||
			evaluated.Payload().Get("retention").Text() != "checkpoints" {
			t.Fatalf("evaluated diagnostic = (%+v, %t)", evaluated, ok)
		}
		decision, ok := findDiagnosticRecord(records, "receive.output_recovery_decision")
		if !ok ||
			decision.Payload().Get("share_instance_id").Text() != evaluated.Payload().Get("share_instance_id").Text() ||
			decision.Payload().Get("action").Text() != "exit" ||
			decision.Payload().Get("reason").Text() != "transfer_failure" ||
			decision.Payload().Get("retention").Text() != "checkpoints" {
			t.Fatalf("decision diagnostic = (%+v, %t)", decision, ok)
		}
	})

	t.Run("post-completion cleanup pending logs transfer_completed instead of numeric enum", func(t *testing.T) {
		records := runWithRecords(t, func(authority *retainedAttemptAuthority) {
			authority.retirement = output.OperationCleanupPending
		}, nil, func(context.Context, preparedRequest, Dependencies, *getOutputPreparation) attemptOutcome {
			return transferAttemptOutcome(SettlementInput{
				Result:     postCompletionRetirementJobResult(t, errors.New("retire scratch dir failed"), transferfault.Fault{}, 0),
				Retirement: output.OperationCleanupPending,
			})
		})
		evaluated, ok := findDiagnosticRecord(records, "receive.output_recovery_evaluated")
		if !ok ||
			evaluated.Payload().Get("outcome").Text() != "failed" ||
			evaluated.Payload().Get("failure_class").Text() != "local" ||
			evaluated.Payload().Get("reason").Text() != "transfer_completed" ||
			evaluated.Payload().Get("retention").Text() != "cleanup_pending" ||
			!evaluated.Payload().Get("cleanup_pending").Bool() {
			t.Fatalf("cleanup pending evaluated diagnostic = (%+v, %t)", evaluated, ok)
		}
	})

	t.Run("unclassified zero reason logs unclassified", func(t *testing.T) {
		records := runWithRecords(t, nil, nil, func(context.Context, preparedRequest, Dependencies, *getOutputPreparation) attemptOutcome {
			return attemptOutcome{}
		})
		evaluated, ok := findDiagnosticRecord(records, "receive.output_recovery_evaluated")
		if !ok ||
			evaluated.Payload().Get("outcome").Text() != "failed" ||
			evaluated.Payload().Get("failure_class").Text() != "local" ||
			evaluated.Payload().Get("reason").Text() != "unclassified" {
			t.Fatalf("unclassified evaluated diagnostic = (%+v, %t)", evaluated, ok)
		}
	})
}

var _ output.OperationControl = (*retainedAttemptAuthority)(nil)

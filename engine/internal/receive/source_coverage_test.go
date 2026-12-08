package receive

import (
	"context"
	"errors"
	"testing"

	"github.com/windshare/windshare/core/link"
	"github.com/windshare/windshare/core/transfer"
	"github.com/windshare/windshare/engine/internal/task"
)

func TestSourceOmissionsDoNotOfferRetryOrClaimRetainedCheckpoints(t *testing.T) {
	prepared, authority := recoveryTestPreparation(t)
	request := Request{
		Capability: link.Link{Suite: link.SuiteSenderAuthenticated}, Connectivity: ConnectivityRelayOnly,
		OnPause: func(context.Context, Pause) (RecoveryAction, error) {
			t.Fatal("source omissions offered a retry of already-published content")
			return RecoveryExit, nil
		},
	}
	attempts := 0
	completed := runOperation(t.Context(), request, Dependencies{}, func(_ context.Context, _ preparedRequest, _ Dependencies, retained *getOutputPreparation) task.Completion[Result] {
		attempts++
		*retained = prepared
		job := successfulJobResult(t)
		job.Progress.SourceOmittedEntries = 1
		result, err := Settle(SettlementInput{Result: job})
		if err != nil {
			t.Fatal(err)
		}
		return result
	})
	if attempts != 1 || authority.closes != 1 || authority.discards != 0 ||
		completed.Outcome != task.OutcomePartial || completed.FailureClass != task.FailureLocal ||
		completed.Value.Recovery != (RecoveryOutcome{Reason: RecoverySourceOmitted}) {
		t.Fatalf("source omission recovery=%+v attempts=%d closes=%d discards=%d", completed, attempts, authority.closes, authority.discards)
	}
}

func TestSourceOmissionsPreserveActualFailurePrecedence(t *testing.T) {
	cleanup := errors.New("cleanup failed")
	for _, test := range []struct {
		name           string
		mutate         func(*SettlementInput)
		outcome        task.Outcome
		wantOmittedErr bool
		wantCode       FailureCode
		wantCleanup    bool
		wantReason     RecoveryReason
	}{
		{
			name:           "published",
			mutate:         func(*SettlementInput) {},
			outcome:        task.OutcomePartial,
			wantOmittedErr: true,
			wantReason:     RecoverySourceOmitted,
		},
		{
			name:           "cleanup",
			mutate:         func(input *SettlementInput) { input.OutputCleanupError = cleanup },
			outcome:        task.OutcomeFailed,
			wantOmittedErr: true,
			wantCleanup:    true,
			wantReason:     RecoverySourceOmitted,
		},
		{
			name:       "inconsistent publication",
			mutate:     func(input *SettlementInput) { input.Result.Progress.PublishedBytes-- },
			outcome:    task.OutcomeFailed,
			wantCode:   FailureOutputContract,
			wantReason: RecoveryContractFailure,
		},
		{
			name: "paused",
			mutate: func(input *SettlementInput) {
				input.Result.Outcome = transfer.DirectTreeOutcomePaused
				input.ContextError = context.Canceled
			},
			outcome:    task.OutcomePaused,
			wantReason: RecoveryTransferFailure,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			input := SettlementInput{Result: successfulJobResult(t)}
			input.Result.Progress.SourceOmittedEntries = 2
			test.mutate(&input)
			completed, err := Settle(input)
			failure, ok := errors.AsType[Failure](completed.Err)
			if err != nil || !ok || !completed.Settlement.Valid() || completed.Outcome != test.outcome ||
				(failure.Local == LocalSourceOmitted) != test.wantOmittedErr ||
				failure.Code != test.wantCode ||
				completed.Value.Recovery.Reason != test.wantReason {
				t.Fatalf("unexpected source omission settlement: %+v failure=%+v err=%v", completed, failure, err)
			}
			if test.wantCleanup {
				if errors.Is(completed.Err, cleanup) || !errors.Is(completed.CleanupError, cleanup) ||
					completed.CleanupClass != task.FailureLocal || !completed.Value.Recovery.NeedsInspection() {
					t.Fatalf("cleanup failure violated orthogonal contract: %+v", completed)
				}
			}
		})
	}
}

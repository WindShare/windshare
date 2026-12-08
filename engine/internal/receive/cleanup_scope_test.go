package receive

import (
	"context"
	"errors"
	"testing"

	"github.com/windshare/windshare/connectivity/relayset"
	"github.com/windshare/windshare/core/link"
	"github.com/windshare/windshare/core/transfer"
	transferfault "github.com/windshare/windshare/core/transfer/fault"
	"github.com/windshare/windshare/engine/internal/task"
	"github.com/windshare/windshare/engine/output"
	v2 "github.com/windshare/windshare/relay/protocol/v2"
	"github.com/windshare/windshare/transport/relayv2"
)

func TestCleanupScopeStringRepresentations(t *testing.T) {
	for _, tc := range []struct {
		scope CleanupScope
		want  string
	}{
		{CleanupScopeNone, "none"},
		{CleanupScopeOutput, "output"},
		{CleanupScopeRuntime, "runtime"},
		{CleanupScope(99), ""},
	} {
		if got := tc.scope.String(); got != tc.want {
			t.Fatalf("CleanupScope(%d).String() = %q, want %q", tc.scope, got, tc.want)
		}
	}
}

func TestRuntimeCleanupPreservesRetryabilityAndLocalOwnershipWithoutOutputInspection(t *testing.T) {
	sessionTransport, err := transferfault.NewSession(transferfault.ScopeSessionTerminal, transferfault.SessionTransport)
	if err != nil {
		t.Fatal(err)
	}
	accessDenied := &relayv2.RelayError{Code: v2.ErrorAccessDenied}
	runtimeErr := errors.New("receiver session plaintext settlement: unreleased buffer holds")
	outputErr := errors.New("output authority close failed")

	t.Run("network pause with runtime cleanup keeps checkpoints retryable and local cleanup ownership", func(t *testing.T) {
		settled, settleErr := Settle(SettlementInput{
			Result: transfer.JobResult{
				Outcome:          transfer.DirectTreeOutcomePaused,
				TerminationFault: sessionTransport,
			},
			ReplacementError:    accessDenied,
			RuntimeCleanupError: runtimeErr,
		})
		if settleErr != nil {
			t.Fatal(settleErr)
		}
		failure, ok := errors.AsType[Failure](settled.Err)
		rec := settled.Value.Recovery
		if !ok || failure.Fault != sessionTransport || !errors.Is(failure.ReplacementCause, accessDenied) ||
			settled.Outcome != task.OutcomeFailed || settled.FailureClass != task.FailureNetwork ||
			errors.Is(settled.Err, runtimeErr) || settled.CleanupError != runtimeErr ||
			settled.CleanupClass != task.FailureLocal || settled.LocalCleanupError() != runtimeErr ||
			settled.Value.CleanupScope != CleanupScopeRuntime || !settled.Settlement.Valid() ||
			rec.NeedsInspection() || !rec.Retryable() || rec.Reason != RecoveryTransferFailure {
			t.Fatalf("settled = %+v failure=%+v", settled, failure)
		}
	})

	t.Run("voluntary cancel with runtime cleanup surfaces orthogonal runtime failure without inspection", func(t *testing.T) {
		job := successfulJobResult(t)
		job.Outcome = transfer.DirectTreeOutcomePaused
		job.TerminationInterruption = transfer.TransferInterruptionCanceled
		job.TerminationCause = context.Canceled
		settled, settleErr := Settle(SettlementInput{
			Result:              job,
			ContextError:        context.Canceled,
			RuntimeCleanupError: runtimeErr,
		})
		if settleErr != nil {
			t.Fatal(settleErr)
		}
		rec := settled.Value.Recovery
		if settled.Outcome != task.OutcomeFailed || settled.FailureClass != task.FailureLocal ||
			settled.Err != nil || settled.CleanupError != runtimeErr ||
			settled.CleanupClass != task.FailureLocal || settled.LocalCleanupError() != runtimeErr ||
			settled.Value.CleanupScope != CleanupScopeRuntime || !settled.Settlement.Valid() ||
			rec.NeedsInspection() || !rec.Retryable() {
			t.Fatalf("cancel+runtime settled = %+v", settled)
		}
	})

	t.Run("completed transfer with retired output and runtime cleanup does not claim post-completion output retirement failure", func(t *testing.T) {
		settled, settleErr := Settle(SettlementInput{
			Result:              successfulJobResult(t),
			Retirement:          output.OperationRetired,
			RuntimeCleanupError: runtimeErr,
		})
		if settleErr != nil {
			t.Fatal(settleErr)
		}
		rec := settled.Value.Recovery
		if settled.Outcome != task.OutcomeFailed || settled.FailureClass != task.FailureLocal ||
			settled.Err != nil || settled.CleanupError != runtimeErr ||
			settled.CleanupClass != task.FailureLocal || settled.LocalCleanupError() != runtimeErr ||
			settled.Value.CleanupScope != CleanupScopeRuntime || !settled.Settlement.Valid() ||
			rec.Reason != RecoveryTransferCompleted || rec.Retention != RetentionNone ||
			rec.NeedsInspection() || rec.CleanupPending() {
			t.Fatalf("completed+runtime settled = %+v", settled)
		}
	})

	t.Run("preparation failure with runtime cleanup keeps retryable network failure", func(t *testing.T) {
		netErr := errors.New("relay connection dropped")
		settled := settlePreparationFailure(stepNetworkFailure, Failure{Cause: netErr}, nil, cleanupErrors{runtime: runtimeErr})
		rec := settled.Value.Recovery
		if settled.Outcome != task.OutcomeFailed || settled.FailureClass != task.FailureNetwork ||
			!errors.Is(settled.Err, netErr) || errors.Is(settled.Err, runtimeErr) ||
			settled.CleanupError != runtimeErr || settled.CleanupClass != task.FailureLocal ||
			settled.Value.CleanupScope != CleanupScopeRuntime || !settled.Settlement.Valid() ||
			rec.NeedsInspection() || !rec.Retryable() {
			t.Fatalf("prep+runtime settled = %+v", settled)
		}
	})

	t.Run("combined output and runtime cleanup upgrades to output scope and requires inspection", func(t *testing.T) {
		settled, settleErr := Settle(SettlementInput{
			Result: transfer.JobResult{
				Outcome:          transfer.DirectTreeOutcomePaused,
				TerminationFault: sessionTransport,
			},
			OutputCleanupError:  outputErr,
			RuntimeCleanupError: runtimeErr,
		})
		if settleErr != nil {
			t.Fatal(settleErr)
		}
		rec := settled.Value.Recovery
		if settled.Value.CleanupScope != CleanupScopeOutput ||
			!errors.Is(settled.CleanupError, outputErr) || !errors.Is(settled.CleanupError, runtimeErr) ||
			settled.CleanupClass != task.FailureLocal || !settled.Settlement.Valid() ||
			!rec.NeedsInspection() || rec.Retryable() {
			t.Fatalf("combined cleanup settled = %+v", settled)
		}
	})

	t.Run("interactive runOperation allows retry after runtime cleanup failure", func(t *testing.T) {
		prepared, authority := recoveryTestPreparation(t)
		attempts, prompts := 0, 0
		completed := runOperation(t.Context(), Request{
			Capability:   link.Link{Suite: link.SuiteSenderAuthenticated},
			Connectivity: ConnectivityRelayOnly,
			OnPause: func(_ context.Context, pause Pause) (RecoveryAction, error) {
				prompts++
				if !pause.Allows(RecoveryRetry) || pause.Recovery.NeedsInspection() {
					t.Fatalf("runtime cleanup unexpectedly blocked retry: %+v", pause)
				}
				return RecoveryRetry, nil
			},
		}, Dependencies{}, func(_ context.Context, _ preparedRequest, _ Dependencies, retained *getOutputPreparation) task.Completion[Result] {
			attempts++
			if attempts == 1 {
				*retained = prepared
				return settlePreparationFailure(stepNetworkFailure, Failure{Cause: errors.New("connection lost")}, nil, cleanupErrors{runtime: runtimeErr})
			}
			return task.Completion[Result]{Outcome: task.OutcomeSuccess}
		})
		if attempts != 2 || prompts != 1 || completed.Outcome != task.OutcomeSuccess || authority.closes != 1 || authority.discards != 0 {
			t.Fatalf("attempts=%d prompts=%d closes=%d discards=%d completed=%+v",
				attempts, prompts, authority.closes, authority.discards, completed)
		}
	})

	t.Run("uncontinuable share stop with runtime cleanup still auto-retires dead scratch output", func(t *testing.T) {
		prepared, authority := recoveryTestPreparation(t)
		completed := runOperation(t.Context(), Request{
			Capability:   link.Link{Suite: link.SuiteSenderAuthenticated},
			Connectivity: ConnectivityRelayOnly,
		}, Dependencies{}, func(_ context.Context, _ preparedRequest, _ Dependencies, retained *getOutputPreparation) task.Completion[Result] {
			*retained = prepared
			return settlePreparationFailure(
				stepNetworkFailure,
				Failure{Cause: relayset.ErrReceiverShareStopped},
				nil,
				cleanupErrors{runtime: runtimeErr},
			)
		})
		rec := completed.Value.Recovery
		if authority.discards != 1 || authority.closes != 1 ||
			rec.Retention != RetentionDiscarded || !rec.ShareStopped() || rec.NeedsInspection() ||
			completed.Value.CleanupScope != CleanupScopeRuntime ||
			completed.CleanupError != runtimeErr || completed.CleanupClass != task.FailureLocal ||
			!completed.Settlement.Valid() {
			t.Fatalf("discards=%d closes=%d completed=%+v", authority.discards, authority.closes, completed)
		}
	})

	t.Run("trailing authority close upgrades runtime cleanup to output scope and prioritizes output error", func(t *testing.T) {
		prepared, authority := recoveryTestPreparation(t)
		authority.closeErr = outputErr
		completed := runOperation(t.Context(), Request{
			Capability:   link.Link{Suite: link.SuiteSenderAuthenticated},
			Connectivity: ConnectivityRelayOnly,
		}, Dependencies{}, func(_ context.Context, _ preparedRequest, _ Dependencies, retained *getOutputPreparation) task.Completion[Result] {
			*retained = prepared
			return settlePreparationFailure(stepNetworkFailure, Failure{Cause: errors.New("connection lost")}, nil, cleanupErrors{runtime: runtimeErr})
		})
		if completed.Value.CleanupScope != CleanupScopeOutput ||
			!completed.Value.Recovery.NeedsInspection() || completed.Value.Recovery.Retryable() ||
			!errors.Is(completed.CleanupError, outputErr) || !errors.Is(completed.CleanupError, runtimeErr) ||
			completed.CleanupClass != task.FailureLocal || !completed.Settlement.Valid() {
			t.Fatalf("upgraded cleanup completed = %+v", completed)
		}
		joined, ok := completed.CleanupError.(interface{ Unwrap() []error })
		if !ok || len(joined.Unwrap()) < 2 || joined.Unwrap()[0] != outputErr {
			t.Fatalf("expected output cleanup error prioritized first, got %v", completed.CleanupError)
		}
	})
}

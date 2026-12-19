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

	t.Run("network pause with runtime cleanup preserves OutcomePaused, retryability, and local cleanup ownership", func(t *testing.T) {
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
			settled.Outcome != task.OutcomePaused || settled.FailureClass != task.FailureNetwork ||
			errors.Is(settled.Err, runtimeErr) || settled.CleanupError != runtimeErr ||
			settled.CleanupClass != task.FailureLocal || settled.LocalCleanupError() != runtimeErr ||
			settled.Value.CleanupScope != CleanupScopeRuntime || !settled.Settlement.Valid() ||
			rec.NeedsInspection() || !rec.Retryable() || rec.Reason != RecoveryTransferFailure {
			t.Fatalf("settled = %+v failure=%+v", settled, failure)
		}
	})

	t.Run("voluntary cancel with runtime cleanup preserves OutcomePaused and primary cancellation without inspection", func(t *testing.T) {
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
		failure, ok := errors.AsType[Failure](settled.Err)
		rec := settled.Value.Recovery
		if !ok || failure.Interruption != transfer.TransferInterruptionCanceled ||
			settled.Outcome != task.OutcomePaused || settled.FailureClass != task.FailureLocal ||
			errors.Is(settled.Err, runtimeErr) || settled.CleanupError != runtimeErr ||
			settled.CleanupClass != task.FailureLocal || settled.LocalCleanupError() != runtimeErr ||
			settled.Value.CleanupScope != CleanupScopeRuntime || !settled.Settlement.Valid() ||
			rec.NeedsInspection() || !rec.Retryable() {
			t.Fatalf("cancel+runtime settled = %+v failure=%+v", settled, failure)
		}
	})

	t.Run("completed transfer with retired output and runtime cleanup preserves OutcomeSuccess orthogonally", func(t *testing.T) {
		settled, settleErr := Settle(SettlementInput{
			Result:              successfulJobResult(t),
			Retirement:          output.OperationRetired,
			RuntimeCleanupError: runtimeErr,
		})
		if settleErr != nil {
			t.Fatal(settleErr)
		}
		rec := settled.Value.Recovery
		if settled.Outcome != task.OutcomeSuccess || settled.FailureClass != task.FailureNone ||
			settled.Err != nil || settled.PrimaryOrCleanupError() != nil ||
			settled.CleanupError != runtimeErr ||
			settled.CleanupClass != task.FailureLocal || settled.LocalCleanupError() != runtimeErr ||
			settled.Value.CleanupScope != CleanupScopeRuntime || !settled.Settlement.Valid() ||
			rec.Reason != RecoveryTransferCompleted || rec.Retention != RetentionNone ||
			rec.NeedsInspection() || rec.CleanupPending() {
			t.Fatalf("completed+runtime settled = %+v", settled)
		}
	})

	t.Run("partial transfer and source-omitted completion with runtime cleanup preserve OutcomePartial", func(t *testing.T) {
		drift, faultErr := transferfault.NewSource(transferfault.ScopeFileLocal, transferfault.SourceRevisionChanged)
		if faultErr != nil {
			t.Fatal(faultErr)
		}
		partialSettled, settleErr := Settle(SettlementInput{
			Result: transfer.JobResult{
				Outcome:          transfer.DirectTreeOutcomePartial,
				SourceDriftFault: drift,
			},
			RuntimeCleanupError: runtimeErr,
		})
		if settleErr != nil {
			t.Fatal(settleErr)
		}
		if partialSettled.Outcome != task.OutcomePartial || partialSettled.FailureClass != task.FailureSourceDrift ||
			partialSettled.Err == nil || errors.Is(partialSettled.Err, runtimeErr) ||
			partialSettled.CleanupError != runtimeErr || partialSettled.CleanupClass != task.FailureLocal ||
			partialSettled.Value.CleanupScope != CleanupScopeRuntime || !partialSettled.Settlement.Valid() ||
			partialSettled.Value.Recovery.NeedsInspection() {
			t.Fatalf("partial+runtime settled = %+v", partialSettled)
		}

		omitted := successfulJobResult(t)
		omitted.Progress.SourceOmittedEntries = 2
		omittedSettled, settleErr := Settle(SettlementInput{
			Result:              omitted,
			Retirement:          output.OperationRetired,
			RuntimeCleanupError: runtimeErr,
		})
		if settleErr != nil {
			t.Fatal(settleErr)
		}
		failure, ok := errors.AsType[Failure](omittedSettled.Err)
		if !ok || failure.Local != LocalSourceOmitted ||
			omittedSettled.Outcome != task.OutcomePartial || omittedSettled.FailureClass != task.FailureLocal ||
			omittedSettled.CleanupError != runtimeErr || omittedSettled.CleanupClass != task.FailureLocal ||
			omittedSettled.Value.CleanupScope != CleanupScopeRuntime || !omittedSettled.Settlement.Valid() ||
			omittedSettled.Value.Recovery.Reason != RecoverySourceOmitted ||
			omittedSettled.Value.Recovery.Retention != RetentionNone ||
			omittedSettled.Value.Recovery.NeedsInspection() {
			t.Fatalf("source-omitted+runtime settled = %+v failure=%+v", omittedSettled, failure)
		}
	})

	t.Run("preparation failure and caller cancel with runtime cleanup preserve primary error without inspection", func(t *testing.T) {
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

		canceled := settlePreparationFailure(stepLocalFailure, Failure{Cause: context.Canceled}, context.Canceled, cleanupErrors{runtime: runtimeErr})
		if canceled.Outcome != task.OutcomeFailed || canceled.FailureClass != task.FailureLocal ||
			!errors.Is(canceled.Err, context.Canceled) || errors.Is(canceled.Err, runtimeErr) ||
			canceled.CleanupError != runtimeErr || canceled.CleanupClass != task.FailureLocal ||
			canceled.Value.CleanupScope != CleanupScopeRuntime || !canceled.Settlement.Valid() ||
			canceled.Value.Recovery.NeedsInspection() || !canceled.Value.Recovery.Retryable() {
			t.Fatalf("prep-cancel+runtime settled = %+v", canceled)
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

	t.Run("interactive runOperation allows retry after runtime cleanup failure and preserves OutcomeSuccess with prior leak", func(t *testing.T) {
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
		}, Dependencies{}, func(_ context.Context, _ preparedRequest, _ Dependencies, retained *getOutputPreparation) attemptOutcome {
			attempts++
			if attempts == 1 {
				*retained = prepared
				return preparationAttemptOutcome(preparationOutcome{
					step:    stepNetworkFailure,
					failure: Failure{Cause: errors.New("connection lost")},
					cleanup: cleanupErrors{runtime: runtimeErr},
				})
			}
			authority.retirement = output.OperationRetired
			return transferAttemptOutcome(SettlementInput{
				Result:     successfulJobResult(t),
				Retirement: output.OperationRetired,
			})
		})
		rec := completed.Value.Recovery
		if attempts != 2 || prompts != 1 || authority.closes != 1 || authority.discards != 0 ||
			completed.Outcome != task.OutcomeSuccess || completed.FailureClass != task.FailureNone ||
			completed.Err != nil || completed.PrimaryOrCleanupError() != nil ||
			!errors.Is(completed.CleanupError, runtimeErr) ||
			completed.CleanupClass != task.FailureLocal || completed.LocalCleanupError() != runtimeErr ||
			completed.Value.CleanupScope != CleanupScopeRuntime || !completed.Settlement.Valid() ||
			rec.Reason != RecoveryTransferCompleted || rec.Retention != RetentionNone ||
			rec.NeedsInspection() || rec.CleanupPending() {
			t.Fatalf("attempts=%d prompts=%d closes=%d discards=%d completed=%+v",
				attempts, prompts, authority.closes, authority.discards, completed)
		}
	})

	t.Run("interactive runOperation accumulates runtime cleanup errors across multiple retries without duplication", func(t *testing.T) {
		prepared, authority := recoveryTestPreparation(t)
		runtimeErr1 := errors.New("attempt 1 socket close failed")
		runtimeErr2 := errors.New("attempt 2 plaintext settlement leaked")
		finalNetErr := errors.New("attempt 3 relay dropped")
		attempts, prompts := 0, 0
		completed := runOperation(t.Context(), Request{
			Capability:   link.Link{Suite: link.SuiteSenderAuthenticated},
			Connectivity: ConnectivityRelayOnly,
			OnPause: func(_ context.Context, pause Pause) (RecoveryAction, error) {
				prompts++
				if !pause.Allows(RecoveryRetry) || pause.Recovery.NeedsInspection() {
					t.Fatalf("runtime cleanup unexpectedly blocked retry on prompt %d: %+v", prompts, pause)
				}
				if prompts < 3 {
					return RecoveryRetry, nil
				}
				return RecoveryExit, nil
			},
		}, Dependencies{}, func(_ context.Context, _ preparedRequest, _ Dependencies, retained *getOutputPreparation) attemptOutcome {
			attempts++
			switch attempts {
			case 1:
				*retained = prepared
				return preparationAttemptOutcome(preparationOutcome{
					step:    stepNetworkFailure,
					failure: Failure{Cause: errors.New("attempt 1 lost")},
					cleanup: cleanupErrors{runtime: runtimeErr1},
				})
			case 2:
				return transferAttemptOutcome(SettlementInput{
					Result: transfer.JobResult{
						Outcome:          transfer.DirectTreeOutcomePaused,
						TerminationFault: sessionTransport,
					},
					RuntimeCleanupError: runtimeErr2,
				})
			default:
				return preparationAttemptOutcome(preparationOutcome{
					step:    stepNetworkFailure,
					failure: Failure{Cause: finalNetErr},
				})
			}
		})
		rec := completed.Value.Recovery
		if attempts != 3 || prompts != 3 || authority.closes != 1 || authority.discards != 0 ||
			completed.Outcome != task.OutcomeFailed || completed.FailureClass != task.FailureNetwork ||
			!errors.Is(completed.Err, finalNetErr) || errors.Is(completed.Err, runtimeErr1) || errors.Is(completed.Err, runtimeErr2) ||
			!errors.Is(completed.CleanupError, runtimeErr1) || !errors.Is(completed.CleanupError, runtimeErr2) ||
			completed.CleanupClass != task.FailureLocal || completed.Value.CleanupScope != CleanupScopeRuntime ||
			!completed.Settlement.Valid() || rec.Retention != RetentionCheckpoints ||
			rec.NeedsInspection() || !rec.Retryable() {
			t.Fatalf("multi-retry completed=%+v", completed)
		}
		joined, ok := completed.CleanupError.(interface{ Unwrap() []error })
		if !ok || len(joined.Unwrap()) != 2 || joined.Unwrap()[0] != runtimeErr1 || joined.Unwrap()[1] != runtimeErr2 {
			t.Fatalf("expected exactly [runtimeErr1, runtimeErr2] in chronological order, got %v", completed.CleanupError)
		}
	})

	t.Run("interactive retry with prior runtime leak keeps OutcomeSuccess when trailing authority close fails after OperationRetired", func(t *testing.T) {
		prepared, authority := recoveryTestPreparation(t)
		authority.closeErr = outputErr
		attempts := 0
		completed := runOperation(t.Context(), Request{
			Capability:   link.Link{Suite: link.SuiteSenderAuthenticated},
			Connectivity: ConnectivityRelayOnly,
			OnPause: func(_ context.Context, _ Pause) (RecoveryAction, error) {
				return RecoveryRetry, nil
			},
		}, Dependencies{}, func(_ context.Context, _ preparedRequest, _ Dependencies, retained *getOutputPreparation) attemptOutcome {
			attempts++
			if attempts == 1 {
				*retained = prepared
				return preparationAttemptOutcome(preparationOutcome{
					step:    stepNetworkFailure,
					failure: Failure{Cause: errors.New("connection lost")},
					cleanup: cleanupErrors{runtime: runtimeErr},
				})
			}
			authority.retirement = output.OperationRetired
			return transferAttemptOutcome(SettlementInput{
				Result:     successfulJobResult(t),
				Retirement: output.OperationRetired,
			})
		})
		rec := completed.Value.Recovery
		if attempts != 2 || authority.closes != 1 ||
			completed.Outcome != task.OutcomeSuccess || completed.FailureClass != task.FailureNone ||
			completed.Err != nil || completed.PrimaryOrCleanupError() != nil ||
			completed.Value.CleanupScope != CleanupScopeRuntime ||
			!errors.Is(completed.CleanupError, outputErr) || !errors.Is(completed.CleanupError, runtimeErr) ||
			completed.CleanupClass != task.FailureLocal || !completed.Settlement.Valid() ||
			rec.Reason != RecoveryTransferCompleted || rec.Retention != RetentionNone ||
			rec.NeedsInspection() || rec.Retryable() || rec.RetryableAfterInspection() {
			t.Fatalf("retry+retiredCloseErr completed=%+v", completed)
		}
		joined, ok := completed.CleanupError.(interface{ Unwrap() []error })
		if !ok || len(joined.Unwrap()) != 2 || joined.Unwrap()[0] != runtimeErr || joined.Unwrap()[1] != outputErr {
			t.Fatalf("expected chronological [runtimeErr, outputErr], got %v", completed.CleanupError)
		}
	})

	t.Run("unverified private data leaves delivery successful and cleanup available", func(t *testing.T) {
		prepared, authority := recoveryTestPreparation(t)
		authority.retirement = output.OperationCleanupReview
		completed := runOperation(t.Context(), Request{
			Capability: link.Link{Suite: link.SuiteSenderAuthenticated}, Connectivity: ConnectivityRelayOnly,
		}, Dependencies{}, func(_ context.Context, _ preparedRequest, _ Dependencies, retained *getOutputPreparation) attemptOutcome {
			*retained = prepared
			return transferAttemptOutcome(SettlementInput{
				Result: successfulJobResult(t), Retirement: output.OperationCleanupReview,
			})
		})
		rec := completed.Value.Recovery
		if completed.Outcome != task.OutcomeSuccess || completed.FailureClass != task.FailureNone ||
			completed.Err != nil || completed.CleanupError != nil || !completed.Settlement.Valid() ||
			rec.Reason != RecoveryTransferCompleted || rec.Retention != RetentionCleanupReview ||
			!rec.CleanupPending() || rec.NeedsInspection() || rec.RetryableAfterInspection() {
			t.Fatalf("review changed delivery: %+v", completed)
		}
	})

	t.Run("trailing authority close after OperationCleanupPending stays output-scoped and inspection-gated", func(t *testing.T) {
		prepared, authority := recoveryTestPreparation(t)
		authority.closeErr = outputErr
		authority.retirement = output.OperationCleanupPending
		completed := runOperation(t.Context(), Request{
			Capability:   link.Link{Suite: link.SuiteSenderAuthenticated},
			Connectivity: ConnectivityRelayOnly,
		}, Dependencies{}, func(_ context.Context, _ preparedRequest, _ Dependencies, retained *getOutputPreparation) attemptOutcome {
			*retained = prepared
			return transferAttemptOutcome(SettlementInput{
				Result:     successfulJobResult(t),
				Retirement: output.OperationCleanupPending,
			})
		})
		rec := completed.Value.Recovery
		if authority.closes != 1 || completed.Outcome != task.OutcomeFailed || completed.FailureClass != task.FailureLocal ||
			completed.Err != nil || completed.Value.CleanupScope != CleanupScopeOutput ||
			!errors.Is(completed.CleanupError, outputErr) || completed.CleanupClass != task.FailureLocal ||
			!completed.Settlement.Valid() || rec.Retention != RetentionCleanupPending ||
			!rec.NeedsInspection() || !rec.CleanupPending() {
			t.Fatalf("cleanup-pending+closeErr completed=%+v", completed)
		}
	})

	t.Run("trailing authority close after caller cancel preserves SettlementInput.RuntimeError identically to inline Settle", func(t *testing.T) {
		netCause := errors.New("relay session dropped")
		input := SettlementInput{
			Result:       transfer.JobResult{Outcome: transfer.DirectTreeOutcomePaused},
			RuntimeError: netCause,
			ContextError: context.Canceled,
		}
		inlineInput := input
		inlineInput.OutputCleanupError = outputErr
		inline, err := Settle(inlineInput)
		if err != nil {
			t.Fatal(err)
		}

		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		prepared, authority := recoveryTestPreparation(t)
		authority.closeErr = outputErr
		trailing := runOperation(ctx, Request{
			Capability:   link.Link{Suite: link.SuiteSenderAuthenticated},
			Connectivity: ConnectivityRelayOnly,
		}, Dependencies{}, func(_ context.Context, _ preparedRequest, _ Dependencies, retained *getOutputPreparation) attemptOutcome {
			*retained = prepared
			return transferAttemptOutcome(input)
		})
		for label, got := range map[string]task.Completion[Result]{"inline": inline, "trailing": trailing} {
			primary, hasFailure := errors.AsType[Failure](got.Err)
			if !hasFailure || !errors.Is(primary, netCause) ||
				got.Outcome != task.OutcomeFailed || got.FailureClass != task.FailureNetwork ||
				errors.Is(got.Err, outputErr) || !errors.Is(got.CleanupError, outputErr) ||
				got.CleanupClass != task.FailureLocal || got.Value.CleanupScope != CleanupScopeOutput ||
				!got.Settlement.Valid() || !got.Value.Recovery.NeedsInspection() {
				t.Fatalf("%s settled=%+v primary=%+v, want netCause primary + orthogonal outputErr", label, got, primary)
			}
		}
	})

	t.Run("uncontinuable share stop with runtime cleanup still auto-retires dead scratch output", func(t *testing.T) {
		prepared, authority := recoveryTestPreparation(t)
		completed := runOperation(t.Context(), Request{
			Capability:   link.Link{Suite: link.SuiteSenderAuthenticated},
			Connectivity: ConnectivityRelayOnly,
		}, Dependencies{}, func(_ context.Context, _ preparedRequest, _ Dependencies, retained *getOutputPreparation) attemptOutcome {
			*retained = prepared
			return preparationAttemptOutcome(preparationOutcome{
				step:    stepNetworkFailure,
				failure: Failure{Cause: relayset.ErrReceiverShareStopped},
				cleanup: cleanupErrors{runtime: runtimeErr},
			})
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
		}, Dependencies{}, func(_ context.Context, _ preparedRequest, _ Dependencies, retained *getOutputPreparation) attemptOutcome {
			*retained = prepared
			return preparationAttemptOutcome(preparationOutcome{
				step:    stepNetworkFailure,
				failure: Failure{Cause: errors.New("connection lost")},
				cleanup: cleanupErrors{runtime: runtimeErr},
			})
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

	t.Run("uncontinuable share stop with OperationRetired discard close and authority close stays runtime-scoped", func(t *testing.T) {
		discardCloseErr := errors.New("dir lock close failed")
		authorityCloseErr := errors.New("root handle close failed")
		retired := output.OperationRetired
		prepared, authority := recoveryTestPreparation(t)
		authority.discardErr = discardCloseErr
		authority.discardRetirement = &retired
		authority.closeErr = authorityCloseErr
		completed := runOperation(t.Context(), Request{
			Capability:   link.Link{Suite: link.SuiteSenderAuthenticated},
			Connectivity: ConnectivityRelayOnly,
		}, Dependencies{}, func(_ context.Context, _ preparedRequest, _ Dependencies, retained *getOutputPreparation) attemptOutcome {
			*retained = prepared
			return preparationAttemptOutcome(preparationOutcome{
				step:    stepNetworkFailure,
				failure: Failure{Cause: relayset.ErrReceiverShareStopped},
			})
		})
		rec := completed.Value.Recovery
		failure, hasFailure := errors.AsType[Failure](completed.Err)
		if authority.discards != 1 || authority.closes != 1 ||
			!hasFailure || failure.Code != FailureShareStopped ||
			completed.Outcome != task.OutcomeFailed || completed.FailureClass != task.FailureNetwork ||
			completed.Value.CleanupScope != CleanupScopeRuntime ||
			rec.Retention != RetentionDiscarded || rec.ShareStop != ShareStopRelays ||
			rec.NeedsInspection() || rec.CleanupPending() || rec.Retryable() ||
			completed.CleanupClass != task.FailureLocal || completed.LocalCleanupError() == nil ||
			!completed.Settlement.Valid() {
			t.Fatalf("discards=%d closes=%d completed=%+v failure=%+v", authority.discards, authority.closes, completed, failure)
		}
		joined, ok := completed.CleanupError.(interface{ Unwrap() []error })
		if !ok || len(joined.Unwrap()) != 2 || joined.Unwrap()[0] != discardCloseErr || joined.Unwrap()[1] != authorityCloseErr {
			t.Fatalf("expected chronological [discardCloseErr, authorityCloseErr], got %v", completed.CleanupError)
		}
	})

	t.Run("source exhausted auto-retire with trailing authority close stays partial and runtime-scoped", func(t *testing.T) {
		authorityCloseErr := errors.New("root handle close failed")
		prepared, authority := recoveryTestPreparation(t)
		authority.closeErr = authorityCloseErr
		completed := runOperation(t.Context(), Request{
			Capability:   link.Link{Suite: link.SuiteSenderAuthenticated},
			Connectivity: ConnectivityRelayOnly,
		}, Dependencies{}, func(_ context.Context, _ preparedRequest, _ Dependencies, retained *getOutputPreparation) attemptOutcome {
			*retained = prepared
			return transferAttemptOutcome(pureSourceDrift(t))
		})
		rec := completed.Value.Recovery
		failure, hasFailure := errors.AsType[Failure](completed.Err)
		if authority.discards != 1 || authority.closes != 1 ||
			!hasFailure || !failure.Fault.SourceChanged() ||
			completed.Outcome != task.OutcomePartial || completed.FailureClass != task.FailureSourceDrift ||
			completed.Value.CleanupScope != CleanupScopeRuntime ||
			rec.Retention != RetentionDiscarded || !rec.SourceExhausted() ||
			rec.NeedsInspection() || rec.CleanupPending() ||
			!errors.Is(completed.CleanupError, authorityCloseErr) ||
			completed.CleanupClass != task.FailureLocal || completed.LocalCleanupError() == nil ||
			!completed.Settlement.Valid() {
			t.Fatalf("discards=%d closes=%d completed=%+v failure=%+v", authority.discards, authority.closes, completed, failure)
		}
	})

	t.Run("interactive discard on paused transfer with OperationRetired close errors preserves OutcomePaused and runtime scope", func(t *testing.T) {
		discardCloseErr := errors.New("ctrl dir close failed")
		authorityCloseErr := errors.New("root handle close failed")
		retired := output.OperationRetired
		prepared, authority := recoveryTestPreparation(t)
		authority.discardErr = discardCloseErr
		authority.discardRetirement = &retired
		authority.closeErr = authorityCloseErr
		completed := runOperation(t.Context(), Request{
			Capability:   link.Link{Suite: link.SuiteSenderAuthenticated},
			Connectivity: ConnectivityRelayOnly,
			OnPause: func(context.Context, Pause) (RecoveryAction, error) {
				return RecoveryDiscard, nil
			},
		}, Dependencies{}, func(_ context.Context, _ preparedRequest, _ Dependencies, retained *getOutputPreparation) attemptOutcome {
			*retained = prepared
			return transferAttemptOutcome(SettlementInput{
				Result: transfer.JobResult{
					Outcome:          transfer.DirectTreeOutcomePaused,
					TerminationFault: sessionTransport,
				},
			})
		})
		rec := completed.Value.Recovery
		// The interactive discard drops output, so it must not merely retire.
		if authority.discards != 1 || authority.retires != 0 || authority.closes != 1 ||
			completed.Outcome != task.OutcomePaused || completed.FailureClass != task.FailureNetwork ||
			completed.Value.CleanupScope != CleanupScopeRuntime ||
			rec.Retention != RetentionDiscarded || rec.NeedsInspection() || rec.CleanupPending() ||
			completed.CleanupClass != task.FailureLocal || completed.LocalCleanupError() == nil ||
			!completed.Settlement.Valid() {
			t.Fatalf("discards=%d closes=%d completed=%+v", authority.discards, authority.closes, completed)
		}
		joined, ok := completed.CleanupError.(interface{ Unwrap() []error })
		if !ok || len(joined.Unwrap()) != 2 || joined.Unwrap()[0] != discardCloseErr || joined.Unwrap()[1] != authorityCloseErr {
			t.Fatalf("expected chronological [discardCloseErr, authorityCloseErr], got %v", completed.CleanupError)
		}
	})

	t.Run("contract failure with OperationRetired and trailing authority close stays output-scoped and inspection-gated", func(t *testing.T) {
		prepared, authority := recoveryTestPreparation(t)
		authority.retirement = output.OperationRetired
		authority.closeErr = outputErr
		completed := runOperation(t.Context(), Request{
			Capability:   link.Link{Suite: link.SuiteSenderAuthenticated},
			Connectivity: ConnectivityRelayOnly,
		}, Dependencies{}, func(_ context.Context, _ preparedRequest, _ Dependencies, retained *getOutputPreparation) attemptOutcome {
			*retained = prepared
			job := successfulJobResult(t)
			job.Progress.PublishedBytes--
			return transferAttemptOutcome(SettlementInput{
				Result:     job,
				Retirement: output.OperationRetired,
			})
		})
		rec := completed.Value.Recovery
		if authority.discards != 0 || authority.closes != 1 ||
			completed.Outcome != task.OutcomeFailed || completed.FailureClass != task.FailureLocal ||
			completed.Value.CleanupScope != CleanupScopeOutput ||
			rec.Reason != RecoveryContractFailure || rec.Retention != RetentionNone ||
			!rec.NeedsInspection() || !errors.Is(completed.CleanupError, outputErr) ||
			completed.CleanupClass != task.FailureLocal || !completed.Settlement.Valid() {
			t.Fatalf("discards=%d closes=%d completed=%+v", authority.discards, authority.closes, completed)
		}
	})
}

package receive

import (
	"context"
	"errors"
	"testing"

	"github.com/windshare/windshare/connectivity/relayset"
	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/link"
	"github.com/windshare/windshare/core/session"
	"github.com/windshare/windshare/core/transfer"
	transferfault "github.com/windshare/windshare/core/transfer/fault"
	"github.com/windshare/windshare/engine/internal/task"
	"github.com/windshare/windshare/engine/output"
)

func postCompletionRetirementJobResult(
	t *testing.T,
	settlementErr error,
	settlementFault transferfault.Fault,
	sourceOmitted uint64,
) transfer.JobResult {
	t.Helper()
	job := successfulJobResult(t)
	job.Outcome = transfer.DirectTreeOutcomePaused
	job.Settlement = transfer.DirectTreeSettlement{}
	job.SettlementFailure = settlementErr
	job.SettlementFault = settlementFault
	job.Progress.SourceOmittedEntries = sourceOmitted
	return job
}

func TestNonIdleRetainedOutputRequiresInspectionInsteadOfAdvisingRetry(t *testing.T) {
	outputIO, err := transferfault.NewOutput(transferfault.ScopeOutputPause, transferfault.OutputStateIO)
	if err != nil {
		t.Fatal(err)
	}
	peerStop := peerSessionTerminalError(t, session.SessionStoppedCode)
	for _, tc := range []struct {
		name               string
		retirement         output.OperationRetirement
		sourceOmitted      uint64
		runtimeErr         error
		connectionErr      error
		wantOutcome        task.Outcome
		wantClass          task.FailureClass
		wantRetention      ProgressRetention
		wantReason         RecoveryReason
		wantCleanupScope   CleanupScope
		wantNeedsInspect   bool
		wantCleanupPending bool
		wantRetryAfterInsp bool
		wantEvalRecord     bool
	}{
		{
			name:               "non-idle busy operation",
			retirement:         output.OperationRetained,
			wantOutcome:        task.OutcomePaused,
			wantClass:          task.FailureLocal,
			wantRetention:      RetentionCheckpoints,
			wantReason:         RecoveryTransferFailure,
			wantCleanupScope:   CleanupScopeNone,
			wantNeedsInspect:   true,
			wantRetryAfterInsp: true,
			wantEvalRecord:     true,
		},
		{
			name:               "finalize cleanup failure projects failed cleanup_pending",
			retirement:         output.OperationCleanupPending,
			wantOutcome:        task.OutcomeFailed,
			wantClass:          task.FailureLocal,
			wantRetention:      RetentionCleanupPending,
			wantReason:         RecoveryTransferCompleted,
			wantCleanupScope:   CleanupScopeOutput,
			wantNeedsInspect:   true,
			wantCleanupPending: true,
			wantEvalRecord:     true,
		},
		{
			name:               "finalize cleanup failure with source omissions and teardown stop stays failed without share stop",
			retirement:         output.OperationCleanupPending,
			sourceOmitted:      2,
			runtimeErr:         peerStop,
			wantOutcome:        task.OutcomeFailed,
			wantClass:          task.FailureLocal,
			wantRetention:      RetentionCleanupPending,
			wantReason:         RecoverySourceOmitted,
			wantCleanupScope:   CleanupScopeOutput,
			wantNeedsInspect:   true,
			wantCleanupPending: true,
			wantEvalRecord:     true,
		},
		{
			name:             "finalize retired with trailing close error preserves OutcomeSuccess without inspection",
			retirement:       output.OperationRetired,
			wantOutcome:      task.OutcomeSuccess,
			wantClass:        task.FailureNone,
			wantRetention:    RetentionNone,
			wantReason:       RecoveryTransferCompleted,
			wantCleanupScope: CleanupScopeRuntime,
			wantNeedsInspect: false,
			wantEvalRecord:   false,
		},
		{
			name:             "finalize retired with source omissions and teardown stop preserves OutcomePartial without share stop or inspection",
			retirement:       output.OperationRetired,
			sourceOmitted:    2,
			runtimeErr:       peerStop,
			wantOutcome:      task.OutcomePartial,
			wantClass:        task.FailureLocal,
			wantRetention:    RetentionNone,
			wantReason:       RecoverySourceOmitted,
			wantCleanupScope: CleanupScopeRuntime,
			wantNeedsInspect: false,
			wantEvalRecord:   false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prepared, authority := recoveryTestPreparation(t)
			authority.busy = tc.retirement == output.OperationRetained
			authority.retirement = tc.retirement
			stream, err := diagnostics.NewStream(16, nil)
			if err != nil {
				t.Fatal(err)
			}
			prompts := 0
			request := Request{
				Capability:   link.Link{Suite: link.SuiteSenderAuthenticated},
				Connectivity: ConnectivityRelayOnly,
				Diagnostics:  stream.Sink(),
				OnPause: func(context.Context, Pause) (RecoveryAction, error) {
					prompts++
					return RecoveryRetry, nil
				},
			}
			completed := runOperation(t.Context(), request, Dependencies{}, func(_ context.Context, _ preparedRequest, _ Dependencies, retained *getOutputPreparation) attemptOutcome {
				*retained = prepared
				var job transfer.JobResult
				if tc.retirement == output.OperationRetained {
					job = transfer.JobResult{
						Outcome:           transfer.DirectTreeOutcomePaused,
						SettlementFailure: transferfault.Wrap(outputIO, errors.New("pause journal flush failed")),
						SettlementFault:   outputIO,
						Progress:          transfer.ReceiveProgressSnapshot{SourceOmittedEntries: tc.sourceOmitted},
					}
				} else {
					job = postCompletionRetirementJobResult(
						t,
						transferfault.Wrap(outputIO, errors.New("retire control dir failed")),
						outputIO,
						tc.sourceOmitted,
					)
				}
				return transferAttemptOutcome(SettlementInput{
					Result:          job,
					RuntimeError:    tc.runtimeErr,
					ConnectionError: tc.connectionErr,
					Retirement:      tc.retirement,
				})
			})
			stream.Close()
			var records []diagnostics.Record
			for rec := range stream.Records() {
				records = append(records, rec)
			}
			rec := completed.Value.Recovery
			if prompts != 0 || completed.Outcome != tc.wantOutcome || completed.FailureClass != tc.wantClass ||
				completed.Value.CleanupScope != tc.wantCleanupScope ||
				rec.Reason != tc.wantReason || rec.ShareStop != ShareStopUnconfirmed ||
				rec.SourceDrift != SourceDriftNone || rec.NeedsInspection() != tc.wantNeedsInspect ||
				rec.Retention != tc.wantRetention ||
				rec.CleanupPending() != tc.wantCleanupPending || rec.Retryable() ||
				rec.RetryableAfterInspection() != tc.wantRetryAfterInsp {
				t.Fatalf("post-completion/non-idle output outcome=%v class=%v scope=%v recovery=%+v prompts=%d, want outcome=%v class=%v scope=%v retention=%v reason=%v inspect=%t",
					completed.Outcome, completed.FailureClass, completed.Value.CleanupScope, rec, prompts,
					tc.wantOutcome, tc.wantClass, tc.wantCleanupScope, tc.wantRetention, tc.wantReason, tc.wantNeedsInspect)
			}
			if tc.retirement == output.OperationRetained {
				if !errors.Is(completed.Err, completed.Value.Transfer.SettlementFailure) || completed.CleanupError != nil {
					t.Fatalf("retained pause settlement failure = (err=%v cleanup=%v)", completed.Err, completed.CleanupError)
				}
				if failure, ok := errors.AsType[Failure](completed.Err); !ok || failure.Code == FailureShareStopped {
					t.Fatalf("completion failure = (%+v, %t), must preserve local settlement failure instead of FailureShareStopped", failure, ok)
				}
			} else {
				if !completed.Settlement.Valid() || completed.CleanupClass != task.FailureLocal ||
					!errors.Is(completed.CleanupError, completed.Value.Transfer.SettlementFailure) ||
					errors.Is(completed.Err, completed.Value.Transfer.SettlementFailure) {
					t.Fatalf("post-completion retirement violated orthogonal cleanup contract: err=%v cleanup=%v class=%v",
						completed.Err, completed.CleanupError, completed.CleanupClass)
				}
				if tc.sourceOmitted != 0 {
					if failure, ok := errors.AsType[Failure](completed.Err); !ok || failure.Local != LocalSourceOmitted {
						t.Fatalf("primary failure = (%+v, %t), want LocalSourceOmitted", failure, ok)
					}
				} else if completed.Err != nil {
					t.Fatalf("primary Err = %v, want nil when only FinalizeTree(Success) retirement failed", completed.Err)
				}
			}
			eval, ok := findDiagnosticRecord(records, "receive.output_recovery_evaluated")
			if !tc.wantEvalRecord {
				if ok {
					t.Fatalf("completed retired transfer emitted unexpected receive.output_recovery_evaluated: %+v", eval)
				}
				return
			}
			if !ok ||
				eval.Payload().Get("outcome").Text() != tc.wantOutcome.String() ||
				eval.Payload().Get("failure_class").Text() != tc.wantClass.String() ||
				eval.Payload().Get("reason").Text() != tc.wantReason.String() ||
				eval.Payload().Get("retention").Text() != tc.wantRetention.String() ||
				eval.Payload().Get("cleanup_pending").Bool() != tc.wantCleanupPending ||
				!eval.Payload().Get("inspection_required").Bool() ||
				eval.Payload().Get("output_idle").Bool() ||
				eval.Payload().Get("retry_allowed").Bool() {
				t.Fatalf("receive.output_recovery_evaluated = (%+v, %t), want outcome=%s class=%s reason=%s retention=%s",
					eval, ok, tc.wantOutcome, tc.wantClass, tc.wantReason, tc.wantRetention)
			}
		})
	}
}

func TestSettlePostCompletionRetirement(t *testing.T) {
	outputIO, err := transferfault.NewOutput(transferfault.ScopeOutputPause, transferfault.OutputStateIO)
	if err != nil {
		t.Fatal(err)
	}
	outputContract, err := transferfault.NewOutput(transferfault.ScopeOutputPause, transferfault.OutputContract)
	if err != nil {
		t.Fatal(err)
	}
	terminalTransport, err := transferfault.NewSession(transferfault.ScopeSessionTerminal, transferfault.SessionTransport)
	if err != nil {
		t.Fatal(err)
	}
	peerStop := peerSessionTerminalError(t, session.SessionStoppedCode)
	closeCause := errors.New("close dirLock failed")

	t.Run("clean retired completion preserves success and source omitted", func(t *testing.T) {
		settled, err := Settle(SettlementInput{
			Result:     successfulJobResult(t),
			Retirement: output.OperationRetired,
		})
		if err != nil || settled.Outcome != task.OutcomeSuccess || settled.FailureClass != task.FailureNone ||
			settled.Value.Recovery != (RecoveryOutcome{Reason: RecoveryTransferCompleted}) {
			t.Fatalf("clean retired success = (%+v, %v)", settled, err)
		}

		omitted := successfulJobResult(t)
		omitted.Progress.SourceOmittedEntries = 1
		settledOmitted, err := Settle(SettlementInput{
			Result:     omitted,
			Retirement: output.OperationRetired,
		})
		if err != nil || settledOmitted.Outcome != task.OutcomePartial || settledOmitted.FailureClass != task.FailureLocal ||
			settledOmitted.Value.Recovery != (RecoveryOutcome{Retention: RetentionNone, Reason: RecoverySourceOmitted}) {
			t.Fatalf("clean retired source omitted = (%+v, %v)", settledOmitted, err)
		}
	})

	t.Run("retired close failure keeps completion state on non-output CleanupError and suppresses concurrent share stop", func(t *testing.T) {
		settled, err := Settle(SettlementInput{
			Result:       postCompletionRetirementJobResult(t, closeCause, transferfault.Fault{}, 0),
			RuntimeError: peerStop,
			Retirement:   output.OperationRetired,
		})
		if err != nil {
			t.Fatal(err)
		}
		if !settled.Settlement.Valid() || settled.Err != nil || settled.PrimaryOrCleanupError() != nil ||
			!errors.Is(settled.CleanupError, closeCause) || settled.CleanupClass != task.FailureLocal ||
			settled.LocalCleanupError() != settled.CleanupError ||
			settled.Value.CleanupScope != CleanupScopeRuntime {
			t.Fatalf("settled retired close failure = (err=%v cleanup=%v class=%v scope=%v valid=%t), want nil Err and runtime-scoped CleanupError=%v",
				settled.Err, settled.CleanupError, settled.CleanupClass, settled.Value.CleanupScope, settled.Settlement.Valid(), closeCause)
		}
		if settled.Outcome != task.OutcomeSuccess || settled.FailureClass != task.FailureNone ||
			settled.Value.Recovery != (RecoveryOutcome{
				Retention: RetentionNone,
				Reason:    RecoveryTransferCompleted,
			}) || settled.Value.Recovery.NeedsInspection() {
			t.Fatalf("settled retired close failure = %+v", settled)
		}

		omittedSettled, err := Settle(SettlementInput{
			Result:              postCompletionRetirementJobResult(t, closeCause, transferfault.Fault{}, 2),
			RuntimeError:        peerStop,
			RuntimeCleanupError: errors.New("socket close failed"),
			Retirement:          output.OperationRetired,
		})
		if err != nil {
			t.Fatal(err)
		}
		failure, ok := errors.AsType[Failure](omittedSettled.Err)
		if !omittedSettled.Settlement.Valid() || omittedSettled.Outcome != task.OutcomePartial ||
			omittedSettled.FailureClass != task.FailureLocal || !ok || failure.Local != LocalSourceOmitted ||
			!errors.Is(omittedSettled.CleanupError, closeCause) || omittedSettled.CleanupClass != task.FailureLocal ||
			omittedSettled.Value.CleanupScope != CleanupScopeRuntime ||
			omittedSettled.Value.Recovery != (RecoveryOutcome{Retention: RetentionNone, Reason: RecoverySourceOmitted}) ||
			omittedSettled.Value.Recovery.NeedsInspection() {
			t.Fatalf("settled retired omitted close failure = %+v failure=%+v", omittedSettled, failure)
		}

		explicitOutputErr := errors.New("explicit output cleanup error")
		gatedSettled, err := Settle(SettlementInput{
			Result:             postCompletionRetirementJobResult(t, closeCause, transferfault.Fault{}, 0),
			OutputCleanupError: explicitOutputErr,
			Retirement:         output.OperationRetired,
		})
		if err != nil {
			t.Fatal(err)
		}
		if !gatedSettled.Settlement.Valid() || gatedSettled.Outcome != task.OutcomeFailed ||
			gatedSettled.FailureClass != task.FailureLocal || gatedSettled.Err != nil ||
			gatedSettled.Value.CleanupScope != CleanupScopeOutput ||
			!errors.Is(gatedSettled.CleanupError, explicitOutputErr) || !errors.Is(gatedSettled.CleanupError, closeCause) ||
			!gatedSettled.Value.Recovery.NeedsInspection() {
			t.Fatalf("settled retired + explicit output cleanup = %+v", gatedSettled)
		}
	})

	t.Run("cleanup pending always fails closed orthogonally even on nominal success result", func(t *testing.T) {
		settled, err := Settle(SettlementInput{
			Result:     successfulJobResult(t),
			Retirement: output.OperationCleanupPending,
		})
		if err != nil {
			t.Fatal(err)
		}
		cleanupFailure, ok := errors.AsType[Failure](settled.CleanupError)
		if !settled.Settlement.Valid() || settled.Err != nil ||
			!ok || cleanupFailure.Code != FailureOutputNeedsAttention || settled.CleanupClass != task.FailureLocal {
			t.Fatalf("settled cleanup pending on success = (err=%v cleanup=%v class=%v valid=%t), want nil Err and CleanupError=FailureOutputNeedsAttention",
				settled.Err, settled.CleanupError, settled.CleanupClass, settled.Settlement.Valid())
		}
		if settled.Outcome != task.OutcomeFailed || settled.FailureClass != task.FailureLocal ||
			settled.Value.Recovery != (RecoveryOutcome{
				Retention: RetentionCleanupPending,
				Reason:    RecoveryTransferCompleted,
			}) || !settled.Value.Recovery.NeedsInspection() {
			t.Fatalf("settled cleanup pending on success = %+v", settled)
		}
	})

	t.Run("cleanup pending with OutputStateIO and source omissions keeps LocalSourceOmitted primary and retirement in CleanupError", func(t *testing.T) {
		settled, err := Settle(SettlementInput{
			Result:          postCompletionRetirementJobResult(t, transferfault.Wrap(outputIO, closeCause), outputIO, 1),
			ConnectionError: relayset.ErrReceiverShareStopped,
			Retirement:      output.OperationCleanupPending,
		})
		if err != nil {
			t.Fatal(err)
		}
		failure, ok := errors.AsType[Failure](settled.Err)
		if !ok || failure.Local != LocalSourceOmitted || errors.Is(settled.Err, closeCause) {
			t.Fatalf("primary failure = (%+v, %t, err=%v), want LocalSourceOmitted without retirement cause", failure, ok, settled.Err)
		}
		boundary, hasBoundary := errors.AsType[*transferfault.BoundaryError](settled.CleanupError)
		if !settled.Settlement.Valid() || !hasBoundary || boundary.Fault() != outputIO ||
			!errors.Is(settled.CleanupError, closeCause) || settled.CleanupClass != task.FailureLocal {
			t.Fatalf("cleanup failure = (%v, class=%v, valid=%t), want OutputStateIO wrapping %v",
				settled.CleanupError, settled.CleanupClass, settled.Settlement.Valid(), closeCause)
		}
		if settled.Outcome != task.OutcomeFailed || settled.FailureClass != task.FailureLocal ||
			settled.Value.Recovery != (RecoveryOutcome{
				Retention: RetentionCleanupPending,
				Reason:    RecoverySourceOmitted,
			}) || !settled.Value.Recovery.NeedsInspection() {
			t.Fatalf("settled cleanup pending = %+v", settled)
		}
	})

	t.Run("post-completion retirement preserves fault-only, interruption-only, sharing violation, and concurrent teardown errors", func(t *testing.T) {
		outputBusy, err := transferfault.NewOutput(transferfault.ScopeOutputPause, transferfault.OutputFileAlreadyActive)
		if err != nil {
			t.Fatal(err)
		}
		teardownErr := errors.New("teardown close failed")

		faultOnly, err := Settle(SettlementInput{
			Result:     postCompletionRetirementJobResult(t, nil, outputIO, 0),
			Retirement: output.OperationCleanupPending,
		})
		if err != nil || !faultOnly.Settlement.Valid() || faultOnly.Err != nil || faultOnly.CleanupClass != task.FailureLocal {
			t.Fatalf("fault-only retirement = (%+v, %v)", faultOnly, err)
		}
		if cf, ok := errors.AsType[Failure](faultOnly.CleanupError); !ok || cf.Fault != outputIO {
			t.Fatalf("fault-only cleanup = (%+v, %t), want OutputStateIO", cf, ok)
		}

		deadlineOnlyJob := postCompletionRetirementJobResult(t, nil, transferfault.Fault{}, 0)
		deadlineOnlyJob.SettlementInterruption = transfer.TransferInterruptionDeadline
		deadlineOnly, err := Settle(SettlementInput{
			Result:     deadlineOnlyJob,
			Retirement: output.OperationCleanupPending,
		})
		if err != nil || !deadlineOnly.Settlement.Valid() || deadlineOnly.Err != nil || deadlineOnly.CleanupClass != task.FailureLocal {
			t.Fatalf("deadline-only retirement = (%+v, %v)", deadlineOnly, err)
		}
		if cf, ok := errors.AsType[Failure](deadlineOnly.CleanupError); !ok || cf.Interruption != transfer.TransferInterruptionDeadline {
			t.Fatalf("deadline-only cleanup = (%+v, %t), want TransferInterruptionDeadline", cf, ok)
		}

		busyWithTeardown, err := Settle(SettlementInput{
			Result:             postCompletionRetirementJobResult(t, transferfault.Wrap(outputBusy, closeCause), outputBusy, 0),
			OutputCleanupError: teardownErr,
			Retirement:         output.OperationCleanupPending,
		})
		if err != nil || !busyWithTeardown.Settlement.Valid() || busyWithTeardown.Err != nil ||
			busyWithTeardown.CleanupClass != task.FailureLocal ||
			busyWithTeardown.Value.CleanupScope != CleanupScopeOutput ||
			!errors.Is(busyWithTeardown.CleanupError, closeCause) ||
			!errors.Is(busyWithTeardown.CleanupError, teardownErr) {
			t.Fatalf("busy retirement + teardown = (%+v, %v)", busyWithTeardown, err)
		}
		if boundary, ok := errors.AsType[*transferfault.BoundaryError](busyWithTeardown.CleanupError); !ok || boundary.Fault() != outputBusy {
			t.Fatalf("busy retirement fault = (%+v, %t), want OutputFileAlreadyActive", boundary, ok)
		}

		cleanRetiredTeardown, err := Settle(SettlementInput{
			Result:             successfulJobResult(t),
			OutputCleanupError: teardownErr,
			Retirement:         output.OperationRetired,
		})
		if err != nil || !cleanRetiredTeardown.Settlement.Valid() ||
			cleanRetiredTeardown.Outcome != task.OutcomeFailed ||
			cleanRetiredTeardown.FailureClass != task.FailureLocal ||
			cleanRetiredTeardown.Err != nil ||
			!errors.Is(cleanRetiredTeardown.CleanupError, teardownErr) ||
			cleanRetiredTeardown.CleanupClass != task.FailureLocal ||
			cleanRetiredTeardown.Value.CleanupScope != CleanupScopeOutput ||
			cleanRetiredTeardown.Value.Recovery != (RecoveryOutcome{Reason: RecoveryTransferCompleted}.WithInspectionRequired()) {
			t.Fatalf("clean retired + teardown cleanup = (%+v, %v)", cleanRetiredTeardown, err)
		}
	})

	t.Run("contract violations are never masked as RecoveryTransferCompleted", func(t *testing.T) {
		for _, tc := range []struct {
			name          string
			input         func() SettlementInput
			wantRetention ProgressRetention
			wantShareStop ShareStopSource
			wantCode      FailureCode
			wantFault     transferfault.Fault
		}{
			{
				name: "retained nominal success failing PublishedEveryDiscoveredFile",
				input: func() SettlementInput {
					job := successfulJobResult(t)
					job.Progress.PublishedBytes--
					return SettlementInput{Result: job}
				},
				wantRetention: RetentionNone,
				wantCode:      FailureOutputContract,
			},
			{
				name: "retired nominal success failing PublishedEveryDiscoveredFile",
				input: func() SettlementInput {
					job := successfulJobResult(t)
					job.Progress.PublishedBytes--
					return SettlementInput{Result: job, Retirement: output.OperationRetired}
				},
				wantRetention: RetentionNone,
				wantCode:      FailureOutputContract,
			},
			{
				name: "cleanup pending nominal success with reusable partial bytes",
				input: func() SettlementInput {
					job := successfulJobResult(t)
					job.Progress.RestartReusableBytes = 1
					return SettlementInput{Result: job, Retirement: output.OperationCleanupPending}
				},
				wantRetention: RetentionCleanupPending,
				wantCode:      FailureOutputContract,
			},
			{
				name: "retired OutputContract settlement fault",
				input: func() SettlementInput {
					return SettlementInput{
						Result:     postCompletionRetirementJobResult(t, transferfault.Wrap(outputContract, closeCause), outputContract, 0),
						Retirement: output.OperationRetired,
					}
				},
				wantRetention: RetentionNone,
				wantFault:     outputContract,
			},
			{
				name: "cleanup pending OutputContract settlement fault",
				input: func() SettlementInput {
					return SettlementInput{
						Result:     postCompletionRetirementJobResult(t, transferfault.Wrap(outputContract, closeCause), outputContract, 0),
						Retirement: output.OperationCleanupPending,
					}
				},
				wantRetention: RetentionCleanupPending,
				wantFault:     outputContract,
			},
			{
				name: "retired incomplete transfer with session fault stays local contract failure",
				input: func() SettlementInput {
					return SettlementInput{
						Result: transfer.JobResult{
							Outcome:          transfer.DirectTreeOutcomePaused,
							TerminationFault: terminalTransport,
						},
						RuntimeError: peerStop,
						Retirement:   output.OperationRetired,
					}
				},
				wantRetention: RetentionNone,
				wantShareStop: ShareStopSender,
				wantCode:      FailureOutputContract,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				settled, err := Settle(tc.input())
				if err != nil {
					t.Fatal(err)
				}
				rec := settled.Value.Recovery
				failure, hasFailure := errors.AsType[Failure](settled.Err)
				if !settled.Settlement.Valid() ||
					settled.Outcome != task.OutcomeFailed || settled.FailureClass != task.FailureLocal ||
					!hasFailure || failure.Code != tc.wantCode || failure.Fault != tc.wantFault ||
					rec.Reason != RecoveryContractFailure ||
					rec.Retention != tc.wantRetention ||
					rec.ShareStop != tc.wantShareStop ||
					!rec.NeedsInspection() || rec.Retryable() || rec.RetryableAfterInspection() {
					t.Fatalf("contract violation settled = (outcome=%v class=%v failure=%+v rec=%+v), want Failed/Local/ContractFailure code=%v fault=%v retention=%v stop=%v",
						settled.Outcome, settled.FailureClass, failure, rec, tc.wantCode, tc.wantFault, tc.wantRetention, tc.wantShareStop)
				}
			})
		}
	})
}

func TestRunOperationContractFailurePreservesReasonAcrossRetirementStates(t *testing.T) {
	for _, tc := range []struct {
		name          string
		retirement    output.OperationRetirement
		wantRetention ProgressRetention
	}{
		{name: "retained", retirement: output.OperationRetained, wantRetention: RetentionCheckpoints},
		{name: "cleanup pending", retirement: output.OperationCleanupPending, wantRetention: RetentionCleanupPending},
		{name: "retired", retirement: output.OperationRetired, wantRetention: RetentionNone},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prepared, authority := recoveryTestPreparation(t)
			authority.retirement = tc.retirement
			stream, err := diagnostics.NewStream(16, nil)
			if err != nil {
				t.Fatal(err)
			}
			completed := runOperation(t.Context(), Request{
				Capability:   link.Link{Suite: link.SuiteSenderAuthenticated},
				Connectivity: ConnectivityRelayOnly,
				Diagnostics:  stream.Sink(),
			}, Dependencies{}, func(_ context.Context, _ preparedRequest, _ Dependencies, retained *getOutputPreparation) attemptOutcome {
				*retained = prepared
				return transferAttemptOutcome(SettlementInput{
					Result: transfer.JobResult{
						Outcome:                transfer.DirectTreeOutcomePartial,
						SelectionFailureReason: transfer.SelectionFailureReason(99),
					},
				})
			})
			stream.Close()
			var records []diagnostics.Record
			for rec := range stream.Records() {
				records = append(records, rec)
			}
			rec := completed.Value.Recovery
			if completed.Outcome != task.OutcomeFailed || completed.FailureClass != task.FailureLocal ||
				rec.Reason != RecoveryContractFailure ||
				rec.Retention != tc.wantRetention ||
				!rec.NeedsInspection() || rec.Retryable() || rec.RetryableAfterInspection() {
				t.Fatalf("contract failure completion = (outcome=%v class=%v rec=%+v), want Failed/Local/ContractFailure retention=%v",
					completed.Outcome, completed.FailureClass, rec, tc.wantRetention)
			}
			eval, found := findDiagnosticRecord(records, "receive.output_recovery_evaluated")
			if !found ||
				eval.Payload().Get("reason").Text() != RecoveryContractFailure.String() ||
				eval.Payload().Get("retention").Text() != tc.wantRetention.String() ||
				!eval.Payload().Get("inspection_required").Bool() {
				t.Fatalf("receive.output_recovery_evaluated = (%+v, %t), want reason=%s retention=%s",
					eval, found, RecoveryContractFailure, tc.wantRetention)
			}
		})
	}
}

func TestNonIdleRetainedOutputRequiresInspectionAcrossNonRetryableReasons(t *testing.T) {
	unfinishedMissingSelection := func(t *testing.T) attemptOutcome {
		t.Helper()
		job := publishedMissingSelectionResult(t)
		job.Progress.DiscoveredFiles = 2
		job.Progress.DiscoveredBytes = 8
		job.Progress.RestartReusableBytes = 2
		job.Progress.FileOutcomes.PausedFiles = 1
		return transferAttemptOutcome(SettlementInput{Result: job})
	}

	for _, tc := range []struct {
		name        string
		attempt     func(*testing.T) attemptOutcome
		wantOutcome task.Outcome
		wantClass   task.FailureClass
		wantReason  RecoveryReason
	}{
		{
			name: "invalid request",
			attempt: func(*testing.T) attemptOutcome {
				return preparationAttemptOutcome(preparationOutcome{step: stepInvalidRequest, failure: Failure{Code: FailureInvalidInput}})
			},
			wantOutcome: task.OutcomeFailed,
			wantClass:   task.FailureUsage,
			wantReason:  RecoveryInvalidRequest,
		},
		{
			name:        "unfinished missing selection",
			attempt:     unfinishedMissingSelection,
			wantOutcome: task.OutcomePartial,
			wantClass:   task.FailureUsage,
			wantReason:  RecoverySelectionMissing,
		},
		{
			name: "unclassified zero reason",
			attempt: func(*testing.T) attemptOutcome {
				return attemptOutcome{}
			},
			wantOutcome: task.OutcomeFailed,
			wantClass:   task.FailureLocal,
			wantReason:  0,
		},
		{
			name: "confirmed relay share stop",
			attempt: func(*testing.T) attemptOutcome {
				return preparationAttemptOutcome(preparationOutcome{step: stepNetworkFailure, failure: Failure{Cause: relayset.ErrReceiverShareStopped}})
			},
			wantOutcome: task.OutcomeFailed,
			wantClass:   task.FailureNetwork,
			wantReason:  RecoveryTransferFailure,
		},
		{
			name: "exhausted source drift",
			attempt: func(t *testing.T) attemptOutcome {
				return transferAttemptOutcome(pureSourceDrift(t))
			},
			wantOutcome: task.OutcomePartial,
			wantClass:   task.FailureSourceDrift,
			wantReason:  RecoveryTransferFailure,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prepared, authority := recoveryTestPreparation(t)
			authority.busy = true
			stream, err := diagnostics.NewStream(16, nil)
			if err != nil {
				t.Fatal(err)
			}
			prompts := 0
			completed := runOperation(t.Context(), Request{
				Capability:   link.Link{Suite: link.SuiteSenderAuthenticated},
				Connectivity: ConnectivityRelayOnly,
				Diagnostics:  stream.Sink(),
				OnPause: func(context.Context, Pause) (RecoveryAction, error) {
					prompts++
					return RecoveryExit, nil
				},
			}, Dependencies{}, func(_ context.Context, _ preparedRequest, _ Dependencies, retained *getOutputPreparation) attemptOutcome {
				*retained = prepared
				return tc.attempt(t)
			})
			stream.Close()
			var records []diagnostics.Record
			for rec := range stream.Records() {
				records = append(records, rec)
			}
			rec := completed.Value.Recovery
			if prompts != 0 || authority.discards != 0 || authority.closes != 1 ||
				!completed.Settlement.Valid() ||
				completed.Outcome != tc.wantOutcome || completed.FailureClass != tc.wantClass ||
				rec.Retention != RetentionCheckpoints || rec.Reason != tc.wantReason ||
				!rec.NeedsInspection() || rec.Retryable() || rec.RetryableAfterInspection() {
				t.Fatalf("non-idle %s = (outcome=%v class=%v rec=%+v prompts=%d discards=%d closes=%d)",
					tc.name, completed.Outcome, completed.FailureClass, rec, prompts, authority.discards, authority.closes)
			}
			eval, found := findDiagnosticRecord(records, "receive.output_recovery_evaluated")
			if !found ||
				eval.Payload().Get("retention").Text() != RetentionCheckpoints.String() ||
				!eval.Payload().Get("inspection_required").Bool() ||
				eval.Payload().Get("output_idle").Bool() ||
				eval.Payload().Get("retry_allowed").Bool() {
				t.Fatalf("receive.output_recovery_evaluated = (%+v, %t)", eval, found)
			}
		})
	}
}

package receive

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"testing"

	"github.com/windshare/windshare/connectivity/relayset"
	"github.com/windshare/windshare/core/link"
	"github.com/windshare/windshare/core/liveshare"
	"github.com/windshare/windshare/core/senderobject"
	"github.com/windshare/windshare/core/session"
	"github.com/windshare/windshare/core/session/protocolsession"
	"github.com/windshare/windshare/core/transfer"
	transferfault "github.com/windshare/windshare/core/transfer/fault"
	"github.com/windshare/windshare/core/transfer/ordinaryoutput"
	"github.com/windshare/windshare/core/transfer/receivecontract"
	"github.com/windshare/windshare/engine/internal/task"
	"github.com/windshare/windshare/engine/output"
	v2 "github.com/windshare/windshare/relay/protocol/v2"
	"github.com/windshare/windshare/transport/relayv2"
)

func TestInvalidSelectionPreservesProgressWithoutOfferingSameRequestRetry(t *testing.T) {
	for _, interactive := range []bool{false, true} {
		t.Run(fmt.Sprintf("interactive=%t", interactive), func(t *testing.T) {
			prepared, authority := recoveryTestPreparation(t)
			attempts := 0
			request := Request{Capability: link.Link{Suite: link.SuiteSenderAuthenticated}, Connectivity: ConnectivityRelayOnly}
			if interactive {
				request.OnPause = func(context.Context, Pause) (RecoveryAction, error) {
					t.Fatal("invalid selection offered an unchanged-request retry")
					return RecoveryExit, nil
				}
			}
			completed := runOperation(t.Context(), request, Dependencies{}, func(_ context.Context, _ preparedRequest, _ Dependencies, retained *getOutputPreparation) task.Completion[Result] {
				attempts++
				if attempts > 1 {
					t.Fatal("repeated a request whose selection is missing")
				}
				*retained = prepared
				result, err := Settle(SettlementInput{Result: transfer.JobResult{
					Outcome:                    transfer.DirectTreeOutcomePartial,
					SelectionFailureReason:     transfer.SelectionFailureTargetMissing,
					SelectionResolutionFailure: transfer.ErrSelectionTargetMissing,
					Progress: transfer.ReceiveProgressSnapshot{
						Discovery: transfer.DiscoveryComplete, CountersExact: true,
						RestartReusableBytes: 128, PreviouslyPublishedBytes: 256,
						FileOutcomes: transfer.FileOutcomeSummary{PreviouslyPublishedFiles: 1},
					},
				}})
				if err != nil {
					t.Fatal(err)
				}
				return result
			})
			if attempts != 1 || authority.closes != 1 || authority.discards != 0 ||
				completed.FailureClass != task.FailureUsage || completed.Outcome != task.OutcomePartial ||
				completed.Value.Recovery != (RecoveryOutcome{Retention: RetentionCheckpoints, Reason: RecoverySelectionMissing}) {
				t.Fatalf("invalid selection recovery=%+v attempts=%d close=%d discard=%d", completed, attempts, authority.closes, authority.discards)
			}
			progress := completed.Value.Transfer.Progress
			if progress.RestartReusableBytes != 128 || progress.PreviouslyPublishedBytes != 256 ||
				progress.FileOutcomes.PreviouslyPublishedFiles != 1 || completed.Value.Operation != prepared.operation.Intent.OperationID() {
				t.Fatalf("selection failure lost existing progress or operation identity: %+v", completed.Value)
			}
		})
	}
}

func TestRecoveryDistinguishesRequestAndContractFailuresFromRepairableFailures(t *testing.T) {
	outputIO, err := transferfault.NewOutput(transferfault.ScopeOutputPause, transferfault.OutputStateIO)
	if err != nil {
		t.Fatal(err)
	}
	outputContract, err := transferfault.NewOutput(transferfault.ScopeOutputPause, transferfault.OutputContract)
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name           string
		class          task.FailureClass
		failure        Failure
		cleanup        error
		collision      bool
		reason         RecoveryReason
		inspection     bool
		retry          bool
		retryAfterInsp bool
	}{
		{"network", task.FailureNetwork, Failure{Cause: errors.New("connection lost")}, nil, false, RecoveryTransferFailure, false, true, true},
		{"output IO can be repaired", task.FailureLocal, Failure{Fault: outputIO}, nil, false, RecoveryTransferFailure, false, true, true},
		{"collision can be moved", task.FailureLocal, Failure{}, nil, true, RecoveryCollision, false, true, true},
		{"invalid request", task.FailureUsage, Failure{Code: FailureInvalidInput}, nil, false, RecoveryInvalidRequest, false, false, false},
		{"output needs attention", task.FailureLocal, Failure{Code: FailureOutputNeedsAttention}, nil, false, RecoveryOutputAttention, true, false, true},
		{"output contract", task.FailureLocal, Failure{Code: FailureOutputContract}, nil, false, RecoveryContractFailure, true, false, false},
		{"output fault contract", task.FailureLocal, Failure{Fault: outputContract}, nil, false, RecoveryContractFailure, true, false, false},
		{"peer configuration", task.FailureLocal, Failure{Code: FailurePeerConfiguration}, nil, false, RecoveryContractFailure, true, false, false},
		{"dependency contract", task.FailureLocal, Failure{Fault: transferfault.DependencyContractFault()}, nil, false, RecoveryContractFailure, true, false, false},
		{"cleanup failure", task.FailureLocal, Failure{}, errors.New("lease release failed"), false, RecoveryTransferFailure, true, false, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			prepared, authority := recoveryTestPreparation(t)
			attempts, prompts := 0, 0
			request := Request{Capability: link.Link{Suite: link.SuiteSenderAuthenticated}, Connectivity: ConnectivityRelayOnly, OnPause: func(_ context.Context, pause Pause) (RecoveryAction, error) {
				prompts++
				if !test.retry || pause.Recovery.Reason != test.reason || !pause.Allows(RecoveryRetry) || authority.closes != 0 {
					t.Fatalf("inappropriate pause: %+v", pause)
				}
				return RecoveryRetry, nil
			}}
			completed := runOperation(t.Context(), request, Dependencies{}, func(_ context.Context, _ preparedRequest, _ Dependencies, retained *getOutputPreparation) task.Completion[Result] {
				attempts++
				if attempts == 1 {
					*retained = prepared
					if test.collision {
						job := transfer.JobResult{Outcome: transfer.DirectTreeOutcomePartial}
						job.Progress.FileOutcomes.CollisionFiles = 1
						result, err := Settle(SettlementInput{Result: job})
						if err != nil {
							t.Fatal(err)
						}
						return result
					}
					step := stepLocalFailure
					switch test.class {
					case task.FailureUsage:
						step = stepInvalidRequest
					case task.FailureNetwork:
						step = stepNetworkFailure
					}
					return settlePreparationFailure(step, test.failure, nil, test.cleanup)
				}
				if attempts != 2 || !test.retry || retained.operation != prepared.operation {
					t.Fatal("retry changed the retained operation or repeated a terminal failure")
				}
				return task.Completion[Result]{Outcome: task.OutcomeSuccess}
			})
			if test.retry {
				if attempts != 2 || prompts != 1 || completed.Outcome != task.OutcomeSuccess {
					t.Fatalf("repairable failure was not retried: %+v attempts=%d prompts=%d", completed, attempts, prompts)
				}
			} else if attempts != 1 || prompts != 0 || completed.Value.Recovery.Reason != test.reason ||
				completed.Value.Recovery.NeedsInspection() != test.inspection ||
				completed.Value.Recovery.RetryableAfterInspection() != test.retryAfterInsp ||
				completed.Value.Recovery.Retryable() || completed.Value.Recovery.Retention != RetentionCheckpoints {
				t.Fatalf("terminal failure recovery=%+v attempts=%d prompts=%d", completed, attempts, prompts)
			}
			if authority.closes != 1 || authority.discards != 0 {
				t.Fatalf("recovery changed output ownership: close=%d discard=%d", authority.closes, authority.discards)
			}
		})
	}
}

func recoveryTestPreparation(t *testing.T) (getOutputPreparation, *retainedAttemptAuthority) {
	t.Helper()
	selection := getReopenSelection(t, true, nil)
	decision, err := ordinaryoutput.NewSyntheticSelectionShape(ordinaryoutput.ShapeFallbackMultipleRoots)
	if err != nil {
		t.Fatal(err)
	}
	events := []string{}
	source := &layoutRecordingGetOutputAuthority{selection: selection, events: &events}
	admission, err := resolveGetOutputOperation(t.Context(), source, &fixedGetShapeResolver{decision: decision, events: &events}, selection, OutputCreateOrResume, receivecontract.OperationID{})
	if err != nil {
		t.Fatal(err)
	}
	authority := &retainedAttemptAuthority{}
	operation := admission.operation
	operation.Control = authority
	return getOutputPreparation{authority: authority, operation: &operation}, authority
}

func TestStoppedShareRecoveryRetiresRetainedOutputAuthority(t *testing.T) {
	for _, test := range []struct {
		name        string
		interactive bool
		busy        bool
		discardErr  error
		failureCode FailureCode
		retention   ProgressRetention
		reason      RecoveryReason
		inspection  bool
		discards    int
	}{
		{name: "unattended auto-retires", retention: RetentionDiscarded, reason: RecoveryTransferFailure, discards: 1},
		{name: "interactive auto-retires without prompt", interactive: true, retention: RetentionDiscarded, reason: RecoveryTransferFailure, discards: 1},
		{name: "busy skips auto-retire", interactive: true, busy: true, retention: RetentionCheckpoints, reason: RecoveryTransferFailure},
		{name: "discard failure escalates to cleanup pending", interactive: true, discardErr: errors.New("remove scratch failed"), retention: RetentionCleanupPending, reason: RecoveryTransferFailure, inspection: true, discards: 1},
		{name: "preexisting inspection skips auto-retire", interactive: true, failureCode: FailureOutputContract, retention: RetentionCheckpoints, reason: RecoveryContractFailure, inspection: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			prepared, authority := recoveryTestPreparation(t)
			authority.busy, authority.discardErr = test.busy, test.discardErr
			attempts, prompts := 0, 0
			request := Request{Capability: link.Link{Suite: link.SuiteSenderAuthenticated}, Connectivity: ConnectivityRelayOnly}
			if test.interactive {
				request.OnPause = func(_ context.Context, pause Pause) (RecoveryAction, error) {
					prompts++
					t.Fatalf("stopped share must not prompt for pause decision: %+v", pause)
					return RecoveryExit, nil
				}
			}
			completed := runOperation(t.Context(), request, Dependencies{}, func(_ context.Context, _ preparedRequest, _ Dependencies, retained *getOutputPreparation) task.Completion[Result] {
				attempts++
				*retained = prepared
				step := stepNetworkFailure
				if test.failureCode != 0 {
					step = stepLocalFailure
				}
				return settlePreparationFailure(step, Failure{Code: test.failureCode, Cause: relayset.ErrReceiverShareStopped}, nil, nil)
			})
			recovery := completed.Value.Recovery
			if attempts != 1 || prompts != 0 || authority.discards != test.discards ||
				recovery.ShareStop != ShareStopRelays || recovery.Reason != test.reason ||
				recovery.NeedsInspection() != test.inspection ||
				recovery.Retryable() || recovery.Retention != test.retention {
				t.Fatalf("recovery=%+v attempts=%d prompts=%d discards=%d", recovery, attempts, prompts, authority.discards)
			}
			if test.discardErr != nil && !errors.Is(completed.Err, test.discardErr) {
				t.Fatalf("missing discard failure: recovery=%+v err=%v", recovery, completed.Err)
			}
		})
	}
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
		passToSettle       bool
		sourceOmitted      uint64
		runtimeErr         error
		connectionErr      error
		wantOutcome        task.Outcome
		wantClass          task.FailureClass
		wantRetention      ProgressRetention
		wantReason         RecoveryReason
		wantCleanupPending bool
		wantRetryAfterInsp bool
	}{
		{
			name:               "non-idle busy operation",
			retirement:         output.OperationRetained,
			wantOutcome:        task.OutcomePaused,
			wantClass:          task.FailureLocal,
			wantRetention:      RetentionCheckpoints,
			wantReason:         RecoveryTransferFailure,
			wantRetryAfterInsp: true,
		},
		{
			name:               "finalize cleanup failure projects failed cleanup_pending",
			retirement:         output.OperationCleanupPending,
			passToSettle:       true,
			wantOutcome:        task.OutcomeFailed,
			wantClass:          task.FailureLocal,
			wantRetention:      RetentionCleanupPending,
			wantReason:         RecoveryTransferCompleted,
			wantCleanupPending: true,
		},
		{
			name:               "finalize cleanup failure with source omissions and teardown stop stays failed without share stop",
			retirement:         output.OperationCleanupPending,
			passToSettle:       true,
			sourceOmitted:      2,
			runtimeErr:         peerStop,
			wantOutcome:        task.OutcomeFailed,
			wantClass:          task.FailureLocal,
			wantRetention:      RetentionCleanupPending,
			wantReason:         RecoverySourceOmitted,
			wantCleanupPending: true,
		},
		{
			name:               "finalize cleanup failure without settlement retirement input still converges",
			retirement:         output.OperationCleanupPending,
			connectionErr:      relayset.ErrReceiverShareStopped,
			wantOutcome:        task.OutcomeFailed,
			wantClass:          task.FailureLocal,
			wantRetention:      RetentionCleanupPending,
			wantReason:         RecoveryTransferCompleted,
			wantCleanupPending: true,
		},
		{
			name:          "finalize retired with trailing close error projects failed completed inspection",
			retirement:    output.OperationRetired,
			passToSettle:  true,
			wantOutcome:   task.OutcomeFailed,
			wantClass:     task.FailureLocal,
			wantRetention: RetentionNone,
			wantReason:    RecoveryTransferCompleted,
		},
		{
			name:          "finalize retired with source omissions and teardown stop suppresses share stop",
			retirement:    output.OperationRetired,
			passToSettle:  true,
			sourceOmitted: 2,
			runtimeErr:    peerStop,
			wantOutcome:   task.OutcomeFailed,
			wantClass:     task.FailureLocal,
			wantRetention: RetentionNone,
			wantReason:    RecoverySourceOmitted,
		},
		{
			name:          "finalize retired without settlement retirement input still clears teardown stop",
			retirement:    output.OperationRetired,
			runtimeErr:    peerStop,
			wantOutcome:   task.OutcomeFailed,
			wantClass:     task.FailureLocal,
			wantRetention: RetentionNone,
			wantReason:    RecoveryTransferCompleted,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prepared, authority := recoveryTestPreparation(t)
			authority.busy = tc.retirement == output.OperationRetained
			authority.retirement = tc.retirement
			prompts := 0
			request := Request{
				Capability:   link.Link{Suite: link.SuiteSenderAuthenticated},
				Connectivity: ConnectivityRelayOnly,
				OnPause: func(context.Context, Pause) (RecoveryAction, error) {
					prompts++
					return RecoveryRetry, nil
				},
			}
			completed := runOperation(t.Context(), request, Dependencies{}, func(_ context.Context, _ preparedRequest, _ Dependencies, retained *getOutputPreparation) task.Completion[Result] {
				*retained = prepared
				input := SettlementInput{
					Result: transfer.JobResult{
						Outcome:           transfer.DirectTreeOutcomePaused,
						SettlementFailure: transferfault.Wrap(outputIO, errors.New("retire control dir failed")),
						SettlementFault:   outputIO,
						Progress:          transfer.ReceiveProgressSnapshot{SourceOmittedEntries: tc.sourceOmitted},
					},
					RuntimeError:    tc.runtimeErr,
					ConnectionError: tc.connectionErr,
				}
				if tc.passToSettle {
					input.Retirement = tc.retirement
				}
				result, settleErr := Settle(input)
				if settleErr != nil {
					t.Fatal(settleErr)
				}
				return result
			})
			rec := completed.Value.Recovery
			if prompts != 0 || completed.Outcome != tc.wantOutcome || completed.FailureClass != tc.wantClass ||
				rec.Reason != tc.wantReason || rec.ShareStop != ShareStopUnconfirmed ||
				rec.SourceDrift != SourceDriftNone || !rec.NeedsInspection() ||
				rec.Retention != tc.wantRetention ||
				rec.CleanupPending() != tc.wantCleanupPending || rec.Retryable() ||
				rec.RetryableAfterInspection() != tc.wantRetryAfterInsp {
				t.Fatalf("non-idle output failure outcome=%v class=%v recovery=%+v prompts=%d, want outcome=%v class=%v retention=%v reason=%v",
					completed.Outcome, completed.FailureClass, rec, prompts,
					tc.wantOutcome, tc.wantClass, tc.wantRetention, tc.wantReason)
			}
			if !errors.Is(completed.Err, completed.Value.Transfer.SettlementFailure) {
				t.Fatalf("settlement failure lost from completion error: %v", completed.Err)
			}
			if failure, ok := errors.AsType[Failure](completed.Err); !ok || failure.Code == FailureShareStopped {
				t.Fatalf("completion failure = (%+v, %t), must preserve local settlement failure instead of FailureShareStopped", failure, ok)
			}
		})
	}
}

func TestSettlePostCompletionRetirement(t *testing.T) {
	outputIO, err := transferfault.NewOutput(transferfault.ScopeOutputPause, transferfault.OutputStateIO)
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

	t.Run("retired close failure suppresses concurrent share stop even for untyped settlement cause", func(t *testing.T) {
		settled, err := Settle(SettlementInput{
			Result: transfer.JobResult{
				Outcome:           transfer.DirectTreeOutcomePaused,
				SettlementFailure: closeCause,
			},
			RuntimeError: peerStop,
			Retirement:   output.OperationRetired,
		})
		if err != nil {
			t.Fatal(err)
		}
		failure, ok := errors.AsType[Failure](settled.Err)
		if !ok || !errors.Is(failure, closeCause) || failure.Code == FailureShareStopped {
			t.Fatalf("primary failure = (%+v, %t), want %v without FailureShareStopped", failure, ok, closeCause)
		}
		if settled.Outcome != task.OutcomeFailed || settled.FailureClass != task.FailureLocal ||
			settled.Value.Recovery != (RecoveryOutcome{
				Retention: RetentionNone,
				Reason:    RecoveryTransferCompleted,
			}.WithInspectionRequired()) {
			t.Fatalf("settled retired close failure = %+v", settled)
		}
	})

	t.Run("cleanup pending always fails closed even on nominal success result", func(t *testing.T) {
		settled, err := Settle(SettlementInput{
			Result:     successfulJobResult(t),
			Retirement: output.OperationCleanupPending,
		})
		if err != nil {
			t.Fatal(err)
		}
		if settled.Outcome != task.OutcomeFailed || settled.FailureClass != task.FailureLocal ||
			settled.Value.Recovery != (RecoveryOutcome{
				Retention: RetentionCleanupPending,
				Reason:    RecoveryTransferCompleted,
			}) || !settled.Value.Recovery.NeedsInspection() {
			t.Fatalf("settled cleanup pending on success = %+v", settled)
		}
	})

	t.Run("cleanup pending with OutputStateIO and teardown stop preserves local failure", func(t *testing.T) {
		settled, err := Settle(SettlementInput{
			Result: transfer.JobResult{
				Outcome:           transfer.DirectTreeOutcomePaused,
				SettlementFailure: transferfault.Wrap(outputIO, closeCause),
				SettlementFault:   outputIO,
				Progress:          transfer.ReceiveProgressSnapshot{SourceOmittedEntries: 1},
			},
			ConnectionError: relayset.ErrReceiverShareStopped,
			Retirement:      output.OperationCleanupPending,
		})
		if err != nil {
			t.Fatal(err)
		}
		failure, ok := errors.AsType[Failure](settled.Err)
		if !ok || failure.Fault != outputIO || failure.Code == FailureShareStopped {
			t.Fatalf("primary failure = (%+v, %t), want OutputStateIO", failure, ok)
		}
		if settled.Outcome != task.OutcomeFailed || settled.FailureClass != task.FailureLocal ||
			settled.Value.Recovery != (RecoveryOutcome{
				Retention: RetentionCleanupPending,
				Reason:    RecoverySourceOmitted,
			}) || !settled.Value.Recovery.NeedsInspection() {
			t.Fatalf("settled cleanup pending = %+v", settled)
		}
	})
}

func TestInteractiveDiscardProjectsRetirementStateAcrossFailures(t *testing.T) {
	retired := output.OperationRetired
	retained := output.OperationRetained
	cleanupPending := output.OperationCleanupPending
	closeErr := errors.New("close handle failed")
	removeErr := errors.New("remove scratch failed")
	for _, tc := range []struct {
		name               string
		discardErr         error
		discardRetirement  *output.OperationRetirement
		closeErr           error
		wantRetention      ProgressRetention
		wantInspection     bool
		wantCleanupPending bool
		wantRetryAfterInsp bool
		wantErr            error
	}{
		{
			name:          "clean discard",
			wantRetention: RetentionDiscarded,
		},
		{
			name:           "clean discard with authority close failure keeps discarded",
			closeErr:       closeErr,
			wantRetention:  RetentionDiscarded,
			wantInspection: true,
			wantErr:        closeErr,
		},
		{
			name:              "discard retired with trailing close failure keeps discarded",
			discardErr:        closeErr,
			discardRetirement: &retired,
			wantRetention:     RetentionDiscarded,
			wantInspection:    true,
			wantErr:           closeErr,
		},
		{
			name:               "discard failed before disk mutation keeps checkpoints",
			discardErr:         context.Canceled,
			discardRetirement:  &retained,
			wantRetention:      RetentionCheckpoints,
			wantInspection:     true,
			wantRetryAfterInsp: true,
			wantErr:            context.Canceled,
		},
		{
			name:               "discard removal failure projects cleanup pending",
			discardErr:         removeErr,
			discardRetirement:  &cleanupPending,
			wantRetention:      RetentionCleanupPending,
			wantInspection:     true,
			wantCleanupPending: true,
			wantErr:            removeErr,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prepared, authority := recoveryTestPreparation(t)
			authority.discardErr = tc.discardErr
			authority.discardRetirement = tc.discardRetirement
			authority.closeErr = tc.closeErr
			prompts := 0
			request := Request{
				Capability:   link.Link{Suite: link.SuiteSenderAuthenticated},
				Connectivity: ConnectivityRelayOnly,
				OnPause: func(context.Context, Pause) (RecoveryAction, error) {
					prompts++
					return RecoveryDiscard, nil
				},
			}
			completed := runOperation(t.Context(), request, Dependencies{}, func(_ context.Context, _ preparedRequest, _ Dependencies, ret *getOutputPreparation) task.Completion[Result] {
				*ret = prepared
				return settlePreparationFailure(stepNetworkFailure, Failure{Cause: errors.New("connection lost")}, nil, nil)
			})
			rec := completed.Value.Recovery
			if prompts != 1 || authority.discards != 1 || authority.closes != 1 ||
				rec.Retention != tc.wantRetention ||
				rec.NeedsInspection() != tc.wantInspection ||
				rec.CleanupPending() != tc.wantCleanupPending ||
				rec.Retryable() ||
				rec.RetryableAfterInspection() != tc.wantRetryAfterInsp {
				t.Fatalf("recovery=%+v prompts=%d discards=%d closes=%d", rec, prompts, authority.discards, authority.closes)
			}
			if tc.wantErr != nil && (!errors.Is(completed.Err, tc.wantErr) || !errors.Is(completed.CleanupError, tc.wantErr)) {
				t.Fatalf("missing discard/close error: err=%v cleanupErr=%v want=%v", completed.Err, completed.CleanupError, tc.wantErr)
			}
		})
	}
}

// pureSourceDrift builds a finalized partial job whose only unpublished file
// changed at the source while every other discovered file was published.
func pureSourceDrift(t *testing.T) SettlementInput {
	t.Helper()
	drift, err := transferfault.NewSource(transferfault.ScopeFileLocal, transferfault.SourceRevisionChanged)
	if err != nil {
		t.Fatal(err)
	}
	return SettlementInput{Result: transfer.JobResult{
		Outcome: transfer.DirectTreeOutcomePartial, SourceDriftFault: drift,
		Files: []transfer.FileJobFailure{{Path: "d/b.txt", Stage: transfer.FailureRevisionOpen, Fault: drift}},
		Progress: transfer.ReceiveProgressSnapshot{
			Discovery: transfer.DiscoveryComplete, CountersExact: true, DiscoveredFiles: 2, PublishedFiles: 1,
			FileOutcomes: transfer.FileOutcomeSummary{DownloadedFiles: 1, FailedFiles: 1},
		},
	}}
}

func TestSourceDriftAutomaticallyRetiresUncontinuableOutput(t *testing.T) {
	for _, test := range []struct {
		name        string
		interactive bool
		busy        bool
		discardErr  error
		class       task.FailureClass
		reason      RecoveryReason
		inspection  bool
		retention   ProgressRetention
		discards    int
	}{
		{name: "unattended auto-retires", class: task.FailureSourceDrift, reason: RecoveryTransferFailure, retention: RetentionDiscarded, discards: 1},
		{name: "interactive auto-retires without prompt", interactive: true, class: task.FailureSourceDrift, reason: RecoveryTransferFailure, retention: RetentionDiscarded, discards: 1},
		{name: "busy skips auto-retire", interactive: true, busy: true, class: task.FailureSourceDrift, reason: RecoveryTransferFailure, retention: RetentionCheckpoints},
		{name: "discard failure preserves source exhaustion and projects cleanup pending", interactive: true, discardErr: errors.New("remove scratch failed"), class: task.FailureLocal, reason: RecoveryTransferFailure, inspection: true, retention: RetentionCleanupPending, discards: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			prepared, authority := recoveryTestPreparation(t)
			authority.busy, authority.discardErr = test.busy, test.discardErr
			attempts, prompts := 0, 0
			request := Request{Capability: link.Link{Suite: link.SuiteSenderAuthenticated}, Connectivity: ConnectivityRelayOnly}
			if test.interactive {
				request.OnPause = func(_ context.Context, pause Pause) (RecoveryAction, error) {
					prompts++
					t.Fatalf("pure source drift must not prompt for pause decision: %+v", pause)
					return RecoveryExit, nil
				}
			}
			completed := runOperation(t.Context(), request, Dependencies{}, func(_ context.Context, _ preparedRequest, _ Dependencies, retained *getOutputPreparation) task.Completion[Result] {
				attempts++
				*retained = prepared
				result, err := Settle(pureSourceDrift(t))
				if err != nil {
					t.Fatal(err)
				}
				return result
			})
			recovery := completed.Value.Recovery
			if attempts != 1 || prompts != 0 || authority.discards != test.discards ||
				completed.FailureClass != test.class || recovery.Reason != test.reason ||
				recovery.NeedsInspection() != test.inspection ||
				recovery.SourceDrift != SourceDriftExhausted || !recovery.SourceExhausted() ||
				!recovery.HasSourceDrift() || !recovery.NeedsNewLink() ||
				recovery.Retryable() || recovery.ShareStopped() ||
				recovery.Retention != test.retention ||
				recovery.CleanupPending() != (test.discardErr != nil) {
				t.Fatalf("recovery=%+v class=%d attempts=%d prompts=%d discards=%d", recovery, completed.FailureClass, attempts, prompts, authority.discards)
			}
			if test.discardErr != nil && !errors.Is(completed.Err, test.discardErr) {
				t.Fatalf("missing discard failure: recovery=%+v err=%v", recovery, completed.Err)
			}
		})
	}
	t.Run("paused mid-transfer source drift auto-retires staged scratch and withholds retry", func(t *testing.T) {
		prepared, authority := recoveryTestPreparation(t)
		input := pureSourceDrift(t)
		input.Result.Files[0].Stage = transfer.FailureBlockTransfer
		input.Result.Progress.FileOutcomes.FailedFiles = 0
		input.Result.Progress.FileOutcomes.PausedFiles = 1
		input.Result.Progress.RestartReusableBytes = 1 << 20
		completed := runOperation(t.Context(), Request{
			Capability: link.Link{Suite: link.SuiteSenderAuthenticated}, Connectivity: ConnectivityRelayOnly,
		}, Dependencies{}, func(_ context.Context, _ preparedRequest, _ Dependencies, retained *getOutputPreparation) task.Completion[Result] {
			*retained = prepared
			result, err := Settle(input)
			if err != nil {
				t.Fatal(err)
			}
			return result
		})
		rec := completed.Value.Recovery
		if completed.FailureClass != task.FailureSourceDrift || authority.discards != 1 ||
			rec.Retention != RetentionDiscarded || rec.Reason != RecoveryTransferFailure ||
			rec.SourceDrift != SourceDriftExhausted || !rec.SourceExhausted() ||
			!rec.NeedsNewLink() || !rec.HasSourceDrift() || rec.Retryable() {
			t.Fatalf("paused source drift = (%+v, class=%d, discards=%d)", rec, completed.FailureClass, authority.discards)
		}
	})
}

func TestSourceDriftKeepsRetryWhileOtherWorkCanFinish(t *testing.T) {
	session, err := transferfault.NewSession(transferfault.ScopeSessionTerminal, transferfault.SessionTransport)
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name   string
		mutate func(*SettlementInput)
		reason RecoveryReason
	}{
		{"interruption", func(input *SettlementInput) {
			input.ContextError = context.Canceled
			input.Result.Outcome = transfer.DirectTreeOutcomePaused
			input.Result.TerminationCause, input.Result.TerminationInterruption = context.Canceled, transfer.TransferInterruptionCanceled
			input.Result.Progress.DiscoveredFiles++
			input.Result.Progress.FileOutcomes.PausedFiles++
			input.Result.Progress.RestartReusableBytes = 1 << 20
		}, RecoveryTransferFailure},
		{"network loss", func(input *SettlementInput) {
			input.ConnectionError = errors.New("relay connection lost")
			input.Result.Outcome = transfer.DirectTreeOutcomePaused
			input.Result.TerminationCause, input.Result.TerminationFault = errors.New("session ended"), session
			input.Result.Progress.DiscoveredFiles++
		}, RecoveryTransferFailure},
		{"collision", func(input *SettlementInput) {
			input.Result.Progress.DiscoveredFiles++
			input.Result.Progress.FileOutcomes.CollisionFiles++
		}, RecoveryCollision},
		{"checkpoint revision conflict", func(input *SettlementInput) {
			input.Result.Progress.DiscoveredFiles++
			input.Result.Progress.FileOutcomes.ItemBlockedFiles++
			input.Result.Progress.FileOutcomes.RevisionConflictFiles++
		}, RecoveryCheckpointRevisionConflict},
		{"unchanged file still unfinished", func(input *SettlementInput) {
			input.Result.Progress.DiscoveredFiles++
		}, RecoveryTransferFailure},
		{"unattributed omitted failure", func(input *SettlementInput) {
			input.Result.OmittedFileFailures = 1
		}, RecoveryTransferFailure},
		{"incomplete discovery", func(input *SettlementInput) {
			input.Result.Progress.Discovery = transfer.DiscoveryOpen
		}, RecoveryTransferFailure},
	} {
		t.Run(test.name, func(t *testing.T) {
			prepared, authority := recoveryTestPreparation(t)
			attempts, prompts := 0, 0
			request := Request{Capability: link.Link{Suite: link.SuiteSenderAuthenticated}, Connectivity: ConnectivityRelayOnly, OnPause: func(_ context.Context, pause Pause) (RecoveryAction, error) {
				prompts++
				if prompts > 1 {
					t.Fatalf("pure drift after retry must auto-retire instead of prompting again: %+v", pause.Recovery)
				}
				if pause.Recovery.Reason != test.reason || pause.Recovery.NeedsNewLink() ||
					pause.Recovery.SourceDrift != SourceDriftPartial || !pause.Recovery.HasSourceDrift() ||
					!pause.Allows(RecoveryRetry) || !pause.Allows(RecoveryDiscard) {
					t.Fatalf("mixed drift pause = %+v", pause.Recovery)
				}
				return RecoveryRetry, nil
			}}
			completed := runOperation(t.Context(), request, Dependencies{}, func(_ context.Context, _ preparedRequest, _ Dependencies, retained *getOutputPreparation) task.Completion[Result] {
				attempts++
				if attempts > 1 {
					result, err := Settle(pureSourceDrift(t))
					if err != nil {
						t.Fatal(err)
					}
					return result
				}
				*retained = prepared
				input := pureSourceDrift(t)
				test.mutate(&input)
				result, err := Settle(input)
				if err != nil {
					t.Fatal(err)
				}
				return result
			})
			recovery := completed.Value.Recovery
			if attempts != 2 || prompts != 1 || authority.discards != 1 || recovery.Retention != RetentionDiscarded ||
				completed.FailureClass != task.FailureSourceDrift ||
				recovery.Reason != RecoveryTransferFailure || recovery.SourceDrift != SourceDriftExhausted ||
				!recovery.NeedsNewLink() || !recovery.HasSourceDrift() || recovery.Retryable() {
				t.Fatalf("recovery=%+v attempts=%d prompts=%d discards=%d", recovery, attempts, prompts, authority.discards)
			}
		})
	}
}

func TestPauseCarriesSettledAttemptCauseAndItemFailures(t *testing.T) {
	terminalTransport, err := transferfault.NewSession(transferfault.ScopeSessionTerminal, transferfault.SessionTransport)
	if err != nil {
		t.Fatal(err)
	}
	paused, _, _, _, _ := testItemFailureSettlementFixtures(t)

	t.Run("wait timeout pause carries settled cause and timed_out file failure", func(t *testing.T) {
		prepared, _ := recoveryTestPreparation(t)
		var observed Pause
		request := Request{
			Capability:   link.Link{Suite: link.SuiteSenderAuthenticated},
			Connectivity: ConnectivityRelayOnly,
			OnPause: func(_ context.Context, pause Pause) (RecoveryAction, error) {
				observed = pause
				return RecoveryExit, nil
			},
		}
		runOperation(t.Context(), request, Dependencies{}, func(_ context.Context, _ preparedRequest, _ Dependencies, retained *getOutputPreparation) task.Completion[Result] {
			*retained = prepared
			settled, settleErr := Settle(SettlementInput{
				Result: transfer.JobResult{
					Outcome:          transfer.DirectTreeOutcomePaused,
					TerminationFault: terminalTransport,
					Files: []transfer.FileJobFailure{{
						Path: "payload.bin", Stage: transfer.FailureBlockTransfer, Fault: terminalTransport, Settlement: paused,
					}},
				},
				ReplacementError: relayset.ErrReceiverWaitExpired,
			})
			if settleErr != nil {
				t.Fatal(settleErr)
			}
			return settled
		})
		if !errors.Is(observed.Cause, relayset.ErrReceiverWaitExpired) {
			t.Fatalf("Pause.Cause = %v, want wrapped %v", observed.Cause, relayset.ErrReceiverWaitExpired)
		}
		if len(observed.ItemFailures.Files) != 1 || observed.ItemFailures.Files[0].Kind != FileFailureTimedOut {
			t.Fatalf("Pause.ItemFailures = %+v, want timed_out file failure", observed.ItemFailures)
		}
	})

	t.Run("authority close timeout after transport pause keeps transfer file failure", func(t *testing.T) {
		prepared, authority := recoveryTestPreparation(t)
		authority.closeErr = context.DeadlineExceeded
		request := Request{
			Capability:   link.Link{Suite: link.SuiteSenderAuthenticated},
			Connectivity: ConnectivityRelayOnly,
		}
		completed := runOperation(t.Context(), request, Dependencies{}, func(_ context.Context, _ preparedRequest, _ Dependencies, retained *getOutputPreparation) task.Completion[Result] {
			*retained = prepared
			settled, settleErr := Settle(SettlementInput{
				Result: transfer.JobResult{
					Outcome:          transfer.DirectTreeOutcomePaused,
					TerminationFault: terminalTransport,
					Files: []transfer.FileJobFailure{{
						Path: "payload.bin", Stage: transfer.FailureBlockTransfer, Fault: terminalTransport, Settlement: paused,
					}},
				},
			})
			if settleErr != nil {
				t.Fatal(settleErr)
			}
			return settled
		})
		if !completed.Value.Recovery.NeedsInspection() ||
			completed.Value.Recovery.Reason != RecoveryTransferFailure ||
			!completed.Value.Recovery.RetryableAfterInspection() ||
			completed.Value.Recovery.Retryable() ||
			!errors.Is(completed.Err, context.DeadlineExceeded) {
			t.Fatalf("completed = %+v, want inspection with close timeout", completed)
		}
		if len(completed.Value.ItemFailures.Files) != 1 || completed.Value.ItemFailures.Files[0].Kind != FileFailureTransfer {
			t.Fatalf("ItemFailures = %+v, want transfer failure unaffected by close timeout", completed.Value.ItemFailures)
		}
	})
}

func TestRetryAfterAuthenticatedOperationKeepsDescriptorAuthRetryable(t *testing.T) {
	publicKey, privateKey, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	capability, err := link.NewSenderAuthenticated(
		bytes.Repeat([]byte{1}, link.ReadSecretBytes),
		publicKey,
		[]string{"https://relay.example"},
	)
	if err != nil {
		t.Fatal(err)
	}
	shareIDRaw, err := base64.RawURLEncoding.Strict().DecodeString(capability.ShareID)
	if err != nil {
		t.Fatal(err)
	}
	corruptedDescriptor, err := senderobject.SealDescriptor(
		capability.PKHash,
		shareIDRaw,
		bytes.Repeat([]byte{9}, sha256.Size),
		privateKey,
		bytes.Repeat([]byte{3}, senderobject.NonceBytes),
		[]byte("descriptor"),
	)
	if err != nil {
		t.Fatal(err)
	}
	capacity, err := liveshare.NewReceiveCapacity(liveshare.ReceiveCapacityLimits{})
	if err != nil {
		t.Fatal(err)
	}
	prepared, authority := recoveryTestPreparation(t)
	attempts, prompts := 0, 0
	request := Request{
		Capability:   capability,
		Connectivity: ConnectivityRelayOnly,
		OnPause: func(_ context.Context, pause Pause) (RecoveryAction, error) {
			prompts++
			if !pause.Allows(RecoveryRetry) || !pause.Allows(RecoveryDiscard) ||
				pause.Recovery.Reason != RecoveryTransferFailure {
				t.Fatalf("prompt %d lost retryable recovery: %+v", prompts, pause)
			}
			if prompts == 1 {
				return RecoveryRetry, nil
			}
			return RecoveryExit, nil
		},
	}
	deps := Dependencies{
		Capacity: capacity,
		ReceiverDial: func(context.Context, relayv2.ReceiverConfig) (relayset.ReceiverConnection, error) {
			return &corruptedDescriptorConnection{descriptor: corruptedDescriptor}, nil
		},
	}
	completed := runOperation(t.Context(), request, deps, func(ctx context.Context, input preparedRequest, deps Dependencies, retained *getOutputPreparation) task.Completion[Result] {
		attempts++
		if attempts == 1 {
			*retained = prepared
			return settlePreparationFailure(stepNetworkFailure, Failure{Cause: errors.New("connection lost")}, nil, nil)
		}
		return runAttempt(ctx, input, deps, retained)
	})
	var typed Failure
	if attempts != 2 || prompts != 2 || authority.closes != 1 ||
		completed.FailureClass != task.FailureNetwork ||
		completed.Value.Recovery.Reason != RecoveryTransferFailure ||
		!completed.Value.Recovery.Retryable() ||
		errors.Is(completed.Err, relayset.ErrReceiverDescriptorAuthentication) ||
		(errors.As(completed.Err, &typed) && typed.Code == FailureCapabilityInvalid) {
		t.Fatalf("retry after auth completed=%+v typed=%+v attempts=%d prompts=%d closes=%d",
			completed, typed, attempts, prompts, authority.closes)
	}
}

func TestRecoveryOutcomeInvariants(t *testing.T) {
	t.Run("zero value fails closed and is distinct from RecoveryTransferCompleted", func(t *testing.T) {
		var zero RecoveryOutcome
		if zero.Reason == RecoveryTransferCompleted || zero.NeedsInspection() || zero.Retryable() || zero.RetryableAfterInspection() {
			t.Fatalf("zero RecoveryOutcome = %+v, want unset non-completed fail-closed", zero)
		}
		prepared, authority := recoveryTestPreparation(t)
		completed := runOperation(t.Context(), Request{
			Capability:   link.Link{Suite: link.SuiteSenderAuthenticated},
			Connectivity: ConnectivityRelayOnly,
		}, Dependencies{}, func(_ context.Context, _ preparedRequest, _ Dependencies, retained *getOutputPreparation) task.Completion[Result] {
			*retained = prepared
			return task.Completion[Result]{
				Outcome:      task.OutcomeFailed,
				FailureClass: task.FailureLocal,
				Err:          ErrInvalidResult,
			}
		})
		if completed.Value.Recovery.Retention != RetentionCheckpoints ||
			completed.Value.Recovery.Reason != 0 ||
			completed.Value.Recovery.Retryable() ||
			authority.closes != 1 {
			t.Fatalf("unclassified failure skipped retained output settlement: %+v", completed)
		}
	})

	t.Run("intrinsic inspection states cannot invert Retryable and normalize identically", func(t *testing.T) {
		for _, tc := range []struct {
			name           string
			outcome        RecoveryOutcome
			wantRetryAfter bool
		}{
			{
				name:           "output attention",
				outcome:        RecoveryOutcome{Retention: RetentionNone, Reason: RecoveryOutputAttention},
				wantRetryAfter: true,
			},
			{
				name:    "contract failure",
				outcome: RecoveryOutcome{Retention: RetentionCheckpoints, Reason: RecoveryContractFailure},
			},
			{
				name:    "cleanup pending",
				outcome: RecoveryOutcome{Retention: RetentionCleanupPending, Reason: RecoveryTransferFailure},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				if !tc.outcome.NeedsInspection() || tc.outcome.Retryable() || tc.outcome.RetryableAfterInspection() != tc.wantRetryAfter {
					t.Fatalf("%s outcome = %+v, want NeedsInspection=true Retryable=false RetryableAfterInspection=%t",
						tc.name, tc.outcome, tc.wantRetryAfter)
				}
				if normalized := tc.outcome.WithInspectionRequired(); normalized != tc.outcome {
					t.Fatalf("%s WithInspectionRequired() = %+v, want canonical %+v", tc.name, normalized, tc.outcome)
				}
			})
		}
	})

	t.Run("clean completion projects RecoveryTransferCompleted and preserves it on authority close failure", func(t *testing.T) {
		settled, err := Settle(SettlementInput{Result: successfulJobResult(t)})
		if err != nil {
			t.Fatal(err)
		}
		if settled.Outcome != task.OutcomeSuccess ||
			settled.Value.Recovery != (RecoveryOutcome{Reason: RecoveryTransferCompleted}) ||
			settled.Value.Recovery.NeedsInspection() ||
			settled.Value.Recovery.Retryable() ||
			settled.Value.Recovery.RetryableAfterInspection() {
			t.Fatalf("settled OutcomeSuccess = %+v", settled)
		}

		closeErr := errors.New("authority close failed")
		completed := runOperation(t.Context(), Request{
			Capability:   link.Link{Suite: link.SuiteSenderAuthenticated},
			Connectivity: ConnectivityRelayOnly,
		}, Dependencies{}, func(_ context.Context, _ preparedRequest, _ Dependencies, retained *getOutputPreparation) task.Completion[Result] {
			retained.authority = &failedOutputAuthority{closeErr: closeErr}
			return task.Completion[Result]{Outcome: task.OutcomeSuccess}
		})
		if completed.Outcome != task.OutcomeFailed ||
			completed.Value.Recovery != (RecoveryOutcome{Reason: RecoveryTransferCompleted}.WithInspectionRequired()) ||
			!completed.Value.Recovery.NeedsInspection() ||
			completed.Value.Recovery.Retryable() ||
			completed.Value.Recovery.RetryableAfterInspection() ||
			!errors.Is(completed.CleanupError, closeErr) {
			t.Fatalf("bare OutcomeSuccess + closeErr = %+v", completed)
		}
	})
}

type corruptedDescriptorConnection struct{ descriptor []byte }

func (*corruptedDescriptorConnection) Endpoint() v2.RelayEndpoint { return v2.RelayEndpoint{} }
func (c *corruptedDescriptorConnection) Descriptor() []byte       { return c.descriptor }
func (*corruptedDescriptorConnection) Channel() protocolsession.FrameChannel {
	panic("unauthenticated channel used")
}
func (*corruptedDescriptorConnection) Done() <-chan struct{} { return nil }
func (*corruptedDescriptorConnection) Err() error            { return nil }
func (*corruptedDescriptorConnection) Close() error          { return nil }

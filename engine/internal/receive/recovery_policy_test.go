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
			completed := runOperation(t.Context(), request, Dependencies{}, func(_ context.Context, _ preparedRequest, _ Dependencies, retained *getOutputPreparation) attemptOutcome {
				attempts++
				if attempts > 1 {
					t.Fatal("repeated a request whose selection is missing")
				}
				*retained = prepared
				return transferAttemptOutcome(SettlementInput{Result: transfer.JobResult{
					Outcome:                    transfer.DirectTreeOutcomePartial,
					SelectionFailureReason:     transfer.SelectionFailureTargetMissing,
					SelectionResolutionFailure: transfer.ErrSelectionTargetMissing,
					Progress: transfer.ReceiveProgressSnapshot{
						Discovery: transfer.DiscoveryComplete, CountersExact: true,
						RestartReusableBytes: 128, PreviouslyPublishedBytes: 256,
						FileOutcomes: transfer.FileOutcomeSummary{PreviouslyPublishedFiles: 1},
					},
				}})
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
			completed := runOperation(t.Context(), request, Dependencies{}, func(_ context.Context, _ preparedRequest, _ Dependencies, retained *getOutputPreparation) attemptOutcome {
				attempts++
				if attempts == 1 {
					*retained = prepared
					if test.collision {
						job := transfer.JobResult{Outcome: transfer.DirectTreeOutcomePartial}
						job.Progress.FileOutcomes.CollisionFiles = 1
						return transferAttemptOutcome(SettlementInput{Result: job})
					}
					step := stepLocalFailure
					switch test.class {
					case task.FailureUsage:
						step = stepInvalidRequest
					case task.FailureNetwork:
						step = stepNetworkFailure
					}
					return preparationAttemptOutcome(preparationOutcome{
						step:    step,
						failure: test.failure,
						cleanup: cleanupErrors{output: test.cleanup},
					})
				}
				if attempts != 2 || !test.retry || retained.operation != prepared.operation {
					t.Fatal("retry changed the retained operation or repeated a terminal failure")
				}
				return transferAttemptOutcome(SettlementInput{Result: successfulJobResult(t)})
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
	operation.RecoveryScope = receivecontract.NewRecoveryScope(validSessionCapability(t))
	return getOutputPreparation{scope: operation.RecoveryScope, authority: authority, operation: &operation}, authority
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
		{name: "busy skips auto-retire", interactive: true, busy: true, retention: RetentionCheckpoints, reason: RecoveryTransferFailure, inspection: true},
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
			completed := runOperation(t.Context(), request, Dependencies{}, func(_ context.Context, _ preparedRequest, _ Dependencies, retained *getOutputPreparation) attemptOutcome {
				attempts++
				*retained = prepared
				step := stepNetworkFailure
				if test.failureCode != 0 {
					step = stepLocalFailure
				}
				return preparationAttemptOutcome(preparationOutcome{
					step:    step,
					failure: Failure{Code: test.failureCode, Cause: relayset.ErrReceiverShareStopped},
				})
			})
			recovery := completed.Value.Recovery
			if attempts != 1 || prompts != 0 || authority.discards != test.discards || authority.retires != 0 ||
				recovery.ShareStop != ShareStopRelays || recovery.Reason != test.reason ||
				recovery.NeedsInspection() != test.inspection ||
				recovery.Retryable() || recovery.Retention != test.retention {
				t.Fatalf("recovery=%+v attempts=%d prompts=%d discards=%d", recovery, attempts, prompts, authority.discards)
			}
			if test.discardErr != nil {
				failure, ok := errors.AsType[Failure](completed.Err)
				if !ok || failure.Code != FailureShareStopped || completed.Outcome != task.OutcomeFailed ||
					completed.FailureClass != task.FailureNetwork ||
					errors.Is(completed.Err, test.discardErr) || !errors.Is(completed.CleanupError, test.discardErr) ||
					completed.CleanupClass != task.FailureLocal || !completed.Settlement.Valid() {
					t.Fatalf("missing discard failure or primary share stop: recovery=%+v class=%d failure=%+v err=%v", recovery, completed.FailureClass, failure, completed.Err)
				}
			}
		})
	}
}

func TestInteractiveDiscardProjectsRetirementStateAcrossFailures(t *testing.T) {
	retired := output.OperationRetired
	retained := output.OperationRetained
	cleanupPending := output.OperationCleanupPending
	closeErr := errors.New("close handle failed")
	authorityCloseErr := errors.New("authority close failed")
	removeErr := errors.New("remove scratch failed")
	for _, tc := range []struct {
		name               string
		discardErr         error
		discardRetirement  *output.OperationRetirement
		closeErr           error
		wantRetention      ProgressRetention
		wantCleanupScope   CleanupScope
		wantInspection     bool
		wantCleanupPending bool
		wantRetryAfterInsp bool
		wantErrs           []error
	}{
		{
			name:             "clean discard",
			wantRetention:    RetentionDiscarded,
			wantCleanupScope: CleanupScopeNone,
		},
		{
			name:             "clean discard with authority close failure keeps discarded with runtime cleanup",
			closeErr:         authorityCloseErr,
			wantRetention:    RetentionDiscarded,
			wantCleanupScope: CleanupScopeRuntime,
			wantErrs:         []error{authorityCloseErr},
		},
		{
			name:              "discard retired with trailing close failure keeps discarded with runtime cleanup",
			discardErr:        closeErr,
			discardRetirement: &retired,
			wantRetention:     RetentionDiscarded,
			wantCleanupScope:  CleanupScopeRuntime,
			wantErrs:          []error{closeErr},
		},
		{
			name:              "discard retired with both discard and authority close failures preserves both under runtime cleanup",
			discardErr:        closeErr,
			discardRetirement: &retired,
			closeErr:          authorityCloseErr,
			wantRetention:     RetentionDiscarded,
			wantCleanupScope:  CleanupScopeRuntime,
			wantErrs:          []error{closeErr, authorityCloseErr},
		},
		{
			name:               "discard failed before disk mutation keeps checkpoints",
			discardErr:         context.Canceled,
			discardRetirement:  &retained,
			wantRetention:      RetentionCheckpoints,
			wantCleanupScope:   CleanupScopeOutput,
			wantInspection:     true,
			wantRetryAfterInsp: true,
			wantErrs:           []error{context.Canceled},
		},
		{
			name:               "discard removal failure projects cleanup pending",
			discardErr:         removeErr,
			discardRetirement:  &cleanupPending,
			wantRetention:      RetentionCleanupPending,
			wantCleanupScope:   CleanupScopeOutput,
			wantInspection:     true,
			wantCleanupPending: true,
			wantErrs:           []error{removeErr},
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
			completed := runOperation(t.Context(), request, Dependencies{}, func(_ context.Context, _ preparedRequest, _ Dependencies, ret *getOutputPreparation) attemptOutcome {
				*ret = prepared
				return preparationAttemptOutcome(preparationOutcome{
					step:    stepNetworkFailure,
					failure: Failure{Cause: errors.New("connection lost")},
				})
			})
			rec := completed.Value.Recovery
			if prompts != 1 || authority.discards != 1 || authority.closes != 1 ||
				completed.FailureClass != task.FailureNetwork ||
				completed.Value.CleanupScope != tc.wantCleanupScope ||
				rec.Retention != tc.wantRetention ||
				rec.NeedsInspection() != tc.wantInspection ||
				rec.CleanupPending() != tc.wantCleanupPending ||
				rec.Retryable() ||
				rec.RetryableAfterInspection() != tc.wantRetryAfterInsp {
				t.Fatalf("scope=%v class=%v recovery=%+v prompts=%d discards=%d closes=%d",
					completed.Value.CleanupScope, completed.FailureClass, rec, prompts, authority.discards, authority.closes)
			}
			if len(tc.wantErrs) > 0 {
				if completed.CleanupClass != task.FailureLocal || completed.LocalCleanupError() == nil || !completed.Settlement.Valid() {
					t.Fatalf("discard/close error violated orthogonal contract: err=%v cleanupErr=%v class=%v",
						completed.Err, completed.CleanupError, completed.CleanupClass)
				}
				for _, wantErr := range tc.wantErrs {
					if errors.Is(completed.Err, wantErr) || !errors.Is(completed.CleanupError, wantErr) {
						t.Fatalf("discard/close error violated orthogonal contract: err=%v cleanupErr=%v want=%v",
							completed.Err, completed.CleanupError, wantErr)
					}
				}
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

func TestUnavailableLastFilePreservesCheckpointsBeforeReadmission(t *testing.T) {
	prepared, authority := recoveryTestPreparation(t)
	unavailable, err := transferfault.NewSource(transferfault.ScopeFileLocal, transferfault.SourceUnavailable)
	if err != nil {
		t.Fatal(err)
	}
	// Opening the source failed before the output could report prior saved ranges.
	input := SettlementInput{Result: transfer.JobResult{
		Outcome: transfer.DirectTreeOutcomePartial,
		Files:   []transfer.FileJobFailure{{Path: "d/b.txt", Stage: transfer.FailureRevisionOpen, Fault: unavailable}},
		Progress: transfer.ReceiveProgressSnapshot{
			Discovery: transfer.DiscoveryComplete, CountersExact: true, DiscoveredFiles: 2, PublishedFiles: 1,
			FileOutcomes: transfer.FileOutcomeSummary{DownloadedFiles: 1, FailedFiles: 1},
		},
	}}
	request := Request{Capability: link.Link{Suite: link.SuiteSenderAuthenticated}, Connectivity: ConnectivityRelayOnly}
	completed := runOperation(t.Context(), request, Dependencies{}, func(_ context.Context, _ preparedRequest, _ Dependencies, retained *getOutputPreparation) attemptOutcome {
		*retained = prepared
		return transferAttemptOutcome(input)
	})
	recovery := completed.Value.Recovery
	if authority.discards != 0 || recovery.Retention != RetentionCheckpoints ||
		!recovery.Retryable() || recovery.HasSourceDrift() || recovery.NeedsNewLink() {
		t.Fatalf("unavailable last file: recovery=%+v discards=%d", recovery, authority.discards)
	}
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
		{name: "busy skips auto-retire", interactive: true, busy: true, class: task.FailureSourceDrift, reason: RecoveryTransferFailure, inspection: true, retention: RetentionCheckpoints},
		{name: "discard failure preserves source exhaustion and projects cleanup pending", interactive: true, discardErr: errors.New("remove scratch failed"), class: task.FailureSourceDrift, reason: RecoveryTransferFailure, inspection: true, retention: RetentionCleanupPending, discards: 1},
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
			completed := runOperation(t.Context(), request, Dependencies{}, func(_ context.Context, _ preparedRequest, _ Dependencies, retained *getOutputPreparation) attemptOutcome {
				attempts++
				*retained = prepared
				return transferAttemptOutcome(pureSourceDrift(t))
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
			if test.discardErr != nil {
				failure, ok := errors.AsType[Failure](completed.Err)
				if !ok || !failure.Fault.SourceChanged() || completed.Outcome != task.OutcomeFailed ||
					errors.Is(completed.Err, test.discardErr) || !errors.Is(completed.CleanupError, test.discardErr) ||
					completed.CleanupClass != task.FailureLocal || !completed.Settlement.Valid() {
					t.Fatalf("missing discard failure or primary source drift: recovery=%+v failure=%+v err=%v", recovery, failure, completed.Err)
				}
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
		}, Dependencies{}, func(_ context.Context, _ preparedRequest, _ Dependencies, retained *getOutputPreparation) attemptOutcome {
			*retained = prepared
			return transferAttemptOutcome(input)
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
			completed := runOperation(t.Context(), request, Dependencies{}, func(_ context.Context, _ preparedRequest, _ Dependencies, retained *getOutputPreparation) attemptOutcome {
				attempts++
				if attempts > 1 {
					return transferAttemptOutcome(pureSourceDrift(t))
				}
				*retained = prepared
				input := pureSourceDrift(t)
				test.mutate(&input)
				return transferAttemptOutcome(input)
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
		runOperation(t.Context(), request, Dependencies{}, func(_ context.Context, _ preparedRequest, _ Dependencies, retained *getOutputPreparation) attemptOutcome {
			*retained = prepared
			return transferAttemptOutcome(SettlementInput{
				Result: transfer.JobResult{
					Outcome:          transfer.DirectTreeOutcomePaused,
					TerminationFault: terminalTransport,
					Files: []transfer.FileJobFailure{{
						Path: "payload.bin", Stage: transfer.FailureBlockTransfer, Fault: terminalTransport, Settlement: paused,
					}},
				},
				ReplacementError: relayset.ErrReceiverWaitExpired,
			})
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
		completed := runOperation(t.Context(), request, Dependencies{}, func(_ context.Context, _ preparedRequest, _ Dependencies, retained *getOutputPreparation) attemptOutcome {
			*retained = prepared
			return transferAttemptOutcome(SettlementInput{
				Result: transfer.JobResult{
					Outcome:          transfer.DirectTreeOutcomePaused,
					TerminationFault: terminalTransport,
					Files: []transfer.FileJobFailure{{
						Path: "payload.bin", Stage: transfer.FailureBlockTransfer, Fault: terminalTransport, Settlement: paused,
					}},
				},
			})
		})
		failure, hasFailure := errors.AsType[Failure](completed.Err)
		if !hasFailure || failure.Fault != terminalTransport ||
			completed.Outcome != task.OutcomeFailed ||
			completed.FailureClass != task.FailureNetwork ||
			!completed.Value.Recovery.NeedsInspection() ||
			completed.Value.Recovery.Reason != RecoveryTransferFailure ||
			!completed.Value.Recovery.RetryableAfterInspection() ||
			completed.Value.Recovery.Retryable() ||
			errors.Is(completed.Err, context.DeadlineExceeded) ||
			!errors.Is(completed.CleanupError, context.DeadlineExceeded) ||
			completed.CleanupClass != task.FailureLocal ||
			!completed.Settlement.Valid() {
			t.Fatalf("completed = %+v failure=%+v, want inspection preserving transport failure alongside orthogonal close timeout", completed, failure)
		}
		if len(completed.Value.ItemFailures.Files) != 1 || completed.Value.ItemFailures.Files[0].Kind != FileFailureTransfer {
			t.Fatalf("ItemFailures = %+v, want transfer failure unaffected by close timeout", completed.Value.ItemFailures)
		}
	})

	t.Run("authority close failure after caller cancellation surfaces solely via CleanupError", func(t *testing.T) {
		prepared, authority := recoveryTestPreparation(t)
		closeErr := errors.New("authority close failed")
		authority.closeErr = closeErr
		completed := runOperation(t.Context(), Request{
			Capability:   link.Link{Suite: link.SuiteSenderAuthenticated},
			Connectivity: ConnectivityRelayOnly,
		}, Dependencies{}, func(_ context.Context, _ preparedRequest, _ Dependencies, retained *getOutputPreparation) attemptOutcome {
			*retained = prepared
			return transferAttemptOutcome(SettlementInput{
				Result: transfer.JobResult{
					Outcome:                 transfer.DirectTreeOutcomePaused,
					TerminationInterruption: transfer.TransferInterruptionCanceled,
					TerminationCause:        context.Canceled,
				},
				ContextError: context.Canceled,
			})
		})
		if completed.Err != nil ||
			completed.Outcome != task.OutcomeFailed || completed.FailureClass != task.FailureLocal ||
			!errors.Is(completed.CleanupError, closeErr) || completed.CleanupClass != task.FailureLocal ||
			!completed.Settlement.Valid() ||
			!completed.Value.Recovery.NeedsInspection() {
			t.Fatalf("completed = %+v, want nil primary Err with orthogonal close failure", completed)
		}
	})

	t.Run("authority close failure after caller cancellation with item failure promotes item failure", func(t *testing.T) {
		outputIO, err := transferfault.NewOutput(transferfault.ScopeFileLocal, transferfault.OutputStateIO)
		if err != nil {
			t.Fatal(err)
		}
		diagErr := errors.New("relay notice")
		closeErr := errors.New("authority close failed")
		for _, tc := range []struct {
			name      string
			job       transfer.JobResult
			wantLocal LocalFailure
			wantFault transferfault.Fault
		}{
			{
				name: "collision file outcome",
				job: transfer.JobResult{
					Outcome:                 transfer.DirectTreeOutcomePaused,
					TerminationInterruption: transfer.TransferInterruptionCanceled,
					TerminationCause:        context.Canceled,
					Progress: transfer.ReceiveProgressSnapshot{
						FileOutcomes: transfer.FileOutcomeSummary{CollisionFiles: 1},
					},
				},
				wantLocal: LocalDestinationCollision,
			},
			{
				name: "per-file output fault",
				job: transfer.JobResult{
					Outcome:                 transfer.DirectTreeOutcomePaused,
					TerminationInterruption: transfer.TransferInterruptionCanceled,
					TerminationCause:        context.Canceled,
					Files: []transfer.FileJobFailure{{
						Path: "payload.bin", Stage: transfer.FailureBlockTransfer, Fault: outputIO,
					}},
				},
				wantFault: outputIO,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				// Without cleanup failure, voluntary cancellation remains the primary reason.
				noCleanup, err := Settle(SettlementInput{
					Result:       tc.job,
					RuntimeError: diagErr,
					ContextError: context.Canceled,
				})
				if err != nil {
					t.Fatal(err)
				}
				noCleanupFailure, ok := errors.AsType[Failure](noCleanup.Err)
				if !ok || noCleanupFailure.Interruption != transfer.TransferInterruptionCanceled {
					t.Fatalf("without cleanup error primary = (%+v, %t), want TransferInterruptionCanceled", noCleanupFailure, ok)
				}

				inline, err := Settle(SettlementInput{
					Result:             tc.job,
					RuntimeError:       diagErr,
					ContextError:       context.Canceled,
					OutputCleanupError: closeErr,
				})
				if err != nil {
					t.Fatal(err)
				}
				prepared, authority := recoveryTestPreparation(t)
				authority.closeErr = closeErr
				trailing := runOperation(t.Context(), Request{
					Capability:   link.Link{Suite: link.SuiteSenderAuthenticated},
					Connectivity: ConnectivityRelayOnly,
				}, Dependencies{}, func(_ context.Context, _ preparedRequest, _ Dependencies, retained *getOutputPreparation) attemptOutcome {
					*retained = prepared
					return transferAttemptOutcome(SettlementInput{
						Result:       tc.job,
						RuntimeError: diagErr,
						ContextError: context.Canceled,
					})
				})
				for label, got := range map[string]task.Completion[Result]{"inline": inline, "trailing": trailing} {
					primary, hasFailure := errors.AsType[Failure](got.Err)
					if !hasFailure || primary.Local != tc.wantLocal || primary.Fault != tc.wantFault ||
						primary.Interruption != 0 ||
						!errors.Is(got.Err, diagErr) ||
						errors.Is(got.Err, closeErr) ||
						!errors.Is(got.CleanupError, closeErr) ||
						got.CleanupClass != task.FailureLocal ||
						got.Outcome != task.OutcomeFailed ||
						got.FailureClass != task.FailureLocal ||
						!got.Settlement.Valid() ||
						!got.Value.Recovery.NeedsInspection() {
						t.Fatalf("%s settled = %+v primary=%+v, want promoted item failure (local=%d fault=%v) + orthogonal closeErr",
							label, got, primary, tc.wantLocal, tc.wantFault)
					}
				}
			})
		}
	})

	t.Run("internal non-caller cancellation stays primary across inline and trailing cleanup", func(t *testing.T) {
		closeErr := errors.New("authority close failed")
		prepared, authority := recoveryTestPreparation(t)
		authority.closeErr = closeErr
		trailingPrep := runOperation(t.Context(), Request{
			Capability:   link.Link{Suite: link.SuiteSenderAuthenticated},
			Connectivity: ConnectivityRelayOnly,
		}, Dependencies{}, func(_ context.Context, _ preparedRequest, _ Dependencies, retained *getOutputPreparation) attemptOutcome {
			*retained = prepared
			return preparationAttemptOutcome(preparationOutcome{
				step:    stepLocalFailure,
				failure: Failure{Cause: context.Canceled},
			})
		})
		if primary, ok := errors.AsType[Failure](trailingPrep.Err); !ok || !errors.Is(primary, context.Canceled) ||
			errors.Is(trailingPrep.Err, closeErr) || !errors.Is(trailingPrep.CleanupError, closeErr) ||
			!trailingPrep.Value.Recovery.NeedsInspection() {
			t.Fatalf("internal preparation cancel + trailing close = %+v, want primary preserved", trailingPrep)
		}

		inlineFallback, err := Settle(SettlementInput{
			Result:             transfer.JobResult{Outcome: transfer.DirectTreeOutcomePaused},
			RuntimeError:       context.Canceled,
			OutputCleanupError: closeErr,
		})
		if err != nil {
			t.Fatal(err)
		}
		if primary, ok := errors.AsType[Failure](inlineFallback.Err); !ok || !errors.Is(primary, context.Canceled) ||
			errors.Is(inlineFallback.Err, closeErr) || !errors.Is(inlineFallback.CleanupError, closeErr) {
			t.Fatalf("internal fallback cancel + inline cleanup = %+v, want primary preserved", inlineFallback)
		}

		fsyncErr := errors.New("journal fsync failed")
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		preparedFallback, authorityFallback := recoveryTestPreparation(t)
		authorityFallback.closeErr = closeErr
		trailingFallback := runOperation(ctx, Request{
			Capability:   link.Link{Suite: link.SuiteSenderAuthenticated},
			Connectivity: ConnectivityRelayOnly,
		}, Dependencies{}, func(_ context.Context, _ preparedRequest, _ Dependencies, retained *getOutputPreparation) attemptOutcome {
			*retained = preparedFallback
			return transferAttemptOutcome(SettlementInput{
				Result: transfer.JobResult{
					Outcome:           transfer.DirectTreeOutcomePaused,
					SettlementFailure: fsyncErr,
				},
				ContextError: context.Canceled,
			})
		})
		if primary, ok := errors.AsType[Failure](trailingFallback.Err); !ok || !errors.Is(primary, fsyncErr) ||
			errors.Is(trailingFallback.Err, closeErr) || !errors.Is(trailingFallback.CleanupError, closeErr) {
			t.Fatalf("caller cancel + settlement cause + trailing close = %+v, want fsyncErr promoted", trailingFallback)
		}
	})

	t.Run("authority close failure after caller deadline preserves deadline primary error", func(t *testing.T) {
		prepared, authority := recoveryTestPreparation(t)
		closeErr := errors.New("authority close failed")
		authority.closeErr = closeErr
		completed := runOperation(t.Context(), Request{
			Capability:   link.Link{Suite: link.SuiteSenderAuthenticated},
			Connectivity: ConnectivityRelayOnly,
		}, Dependencies{}, func(_ context.Context, _ preparedRequest, _ Dependencies, retained *getOutputPreparation) attemptOutcome {
			*retained = prepared
			return transferAttemptOutcome(SettlementInput{
				Result: transfer.JobResult{
					Outcome:                 transfer.DirectTreeOutcomePaused,
					TerminationInterruption: transfer.TransferInterruptionDeadline,
					TerminationCause:        context.DeadlineExceeded,
				},
				ContextError: context.DeadlineExceeded,
			})
		})
		failure, hasFailure := errors.AsType[Failure](completed.Err)
		if !hasFailure || failure.Interruption != transfer.TransferInterruptionDeadline ||
			errors.Is(completed.Err, closeErr) ||
			completed.Outcome != task.OutcomeFailed || completed.FailureClass != task.FailureLocal ||
			!errors.Is(completed.CleanupError, closeErr) || completed.CleanupClass != task.FailureLocal ||
			!completed.Settlement.Valid() ||
			!completed.Value.Recovery.NeedsInspection() {
			t.Fatalf("completed = %+v failure=%+v, want deadline primary Err with orthogonal close failure", completed, failure)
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
	completed := runOperation(t.Context(), request, deps, func(ctx context.Context, input preparedRequest, deps Dependencies, retained *getOutputPreparation) attemptOutcome {
		attempts++
		if attempts == 1 {
			*retained = prepared
			return preparationAttemptOutcome(preparationOutcome{
				step:    stepNetworkFailure,
				failure: Failure{Cause: errors.New("connection lost")},
			})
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
		}, Dependencies{}, func(_ context.Context, _ preparedRequest, _ Dependencies, retained *getOutputPreparation) attemptOutcome {
			*retained = prepared
			return attemptOutcome{}
		})
		if completed.Value.Recovery.Retention != RetentionCheckpoints ||
			completed.Value.Recovery.Reason != 0 ||
			completed.Value.Recovery.Retryable() ||
			authority.closes != 1 {
			t.Fatalf("unclassified failure skipped retained output settlement: %+v", completed)
		}
	})

	t.Run("intrinsic inspection states cannot invert Retryable and preserve lossless orthogonal inspection", func(t *testing.T) {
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
				withOrthogonal := tc.outcome.WithInspectionRequired()
				if !withOrthogonal.Equal(tc.outcome) {
					t.Fatalf("%s WithInspectionRequired() = %+v, want Equal(%+v)", tc.name, withOrthogonal, tc.outcome)
				}
				// Moving out of an intrinsic inspection state must keep the
				// orthogonal inspection flag intact instead of erasing it.
				withOrthogonal.Retention = RetentionCheckpoints
				withOrthogonal.Reason = RecoveryTransferFailure
				if !withOrthogonal.NeedsInspection() || withOrthogonal.Retryable() {
					t.Fatalf("%s lost orthogonal inspection after leaving intrinsic state: %+v", tc.name, withOrthogonal)
				}
			})
		}
	})

	t.Run("orthogonal inspection survives round-trips through intrinsic states and Equal compares observable semantics", func(t *testing.T) {
		inspected := RecoveryOutcome{Retention: RetentionCheckpoints, Reason: RecoveryTransferFailure}.WithInspectionRequired()
		throughCleanup := inspected
		throughCleanup.Retention = RetentionCleanupPending
		canonicalCleanup := RecoveryOutcome{Retention: RetentionCleanupPending, Reason: RecoveryTransferFailure}
		if !throughCleanup.Equal(canonicalCleanup) {
			t.Fatalf("throughCleanup %+v should be semantically Equal to %+v", throughCleanup, canonicalCleanup)
		}
		throughCleanup.Retention = RetentionDiscarded
		if !throughCleanup.NeedsInspection() || throughCleanup.Retryable() {
			t.Fatalf("Retention round-trip erased orthogonal inspection: %+v", throughCleanup)
		}

		throughContract := inspected
		throughContract.Reason = RecoveryContractFailure
		canonicalContract := RecoveryOutcome{Retention: RetentionCheckpoints, Reason: RecoveryContractFailure}
		if !throughContract.Equal(canonicalContract) {
			t.Fatalf("throughContract %+v should be semantically Equal to %+v", throughContract, canonicalContract)
		}
		throughContract.Reason = RecoveryTransferFailure
		if !throughContract.NeedsInspection() || throughContract.Retryable() {
			t.Fatalf("Reason round-trip erased orthogonal inspection: %+v", throughContract)
		}

		plain := RecoveryOutcome{Retention: RetentionCheckpoints, Reason: RecoveryTransferFailure}
		if plain.Equal(inspected) {
			t.Fatalf("Equal must distinguish NeedsInspection=false (%+v) from NeedsInspection=true (%+v)", plain, inspected)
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
		}, Dependencies{}, func(_ context.Context, _ preparedRequest, _ Dependencies, retained *getOutputPreparation) attemptOutcome {
			retained.authority = &failedOutputAuthority{closeErr: closeErr}
			return transferAttemptOutcome(SettlementInput{Result: successfulJobResult(t)})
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

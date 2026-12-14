package receive

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"testing"
	"time"

	"github.com/windshare/windshare/connectivity/relayset"
	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/session"
	"github.com/windshare/windshare/core/session/protocolsession"
	"github.com/windshare/windshare/core/transfer"
	transferfault "github.com/windshare/windshare/core/transfer/fault"
	"github.com/windshare/windshare/engine/internal/task"
	"github.com/windshare/windshare/engine/output"
	v2 "github.com/windshare/windshare/relay/protocol/v2"
	"github.com/windshare/windshare/transport/relayv2"
)

type opaqueCanaryError struct{ value string }

func (e opaqueCanaryError) Error() string { return e.value }

type spoofedMissingSelectionError struct{}

func (spoofedMissingSelectionError) Error() string { return "spoofed missing selection" }
func (spoofedMissingSelectionError) Is(target error) bool {
	return target == transfer.ErrSelectionTargetMissing
}
func TestReceiveSettlementPreservesOutcomeAndFailurePrecedence(t *testing.T) {
	destination := "C:/downloads/result"
	success := successfulJobResult(t)
	sourceDrift, err := transferfault.NewSource(transferfault.ScopeFileLocal, transferfault.SourceRevisionChanged)
	if err != nil {
		t.Fatal(err)
	}
	sessionTerminal, err := transferfault.NewSession(transferfault.ScopeSessionTerminal, transferfault.SessionTransport)
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name       string
		mutate     func(*SettlementInput)
		wantStatus task.Outcome
		wantExit   task.FailureClass
		wantDrift  bool
	}{
		{"success", func(*SettlementInput) {}, task.OutcomeSuccess, task.FailureNone, false},
		{"remote cleanup diagnostic preserves success", func(input *SettlementInput) {
			input.Result.RevisionCleanupFailures = []transfer.RevisionCleanupFailure{{Cause: context.DeadlineExceeded, Interruption: transfer.TransferInterruptionDeadline}}
			input.Result.OmittedRevisionCleanupFailures = 3
		}, task.OutcomeSuccess, task.FailureNone, false},
		{"nominal success invariant failure", func(input *SettlementInput) {
			input.Result.Progress.PublishedBytes--
		}, task.OutcomeFailed, task.FailureLocal, false},
		{"nominal success rejects reusable partial bytes", func(input *SettlementInput) {
			input.Result.Progress.RestartReusableBytes = 1
		}, task.OutcomeFailed, task.FailureLocal, false},
		{"nominal success rejects selection failure reason", func(input *SettlementInput) {
			input.Result.SelectionFailureReason = transfer.SelectionFailureTargetMissing
		}, task.OutcomeFailed, task.FailureLocal, false},
		{"partial missing selection", func(input *SettlementInput) {
			input.Result.Outcome = transfer.DirectTreeOutcomePartial
			input.Result.SelectionFailureReason = transfer.SelectionFailureTargetMissing
			input.Result.SelectionResolutionFailure = fmt.Errorf("selection wrapper: %w", transfer.ErrSelectionTargetMissing)
		}, task.OutcomePartial, task.FailureUsage, false},
		{"exact missing selection outranks caller cancel", func(input *SettlementInput) {
			input.Result.Outcome = transfer.DirectTreeOutcomePartial
			input.Result.SelectionFailureReason = transfer.SelectionFailureTargetMissing
			input.Result.SelectionResolutionFailure = transfer.ErrSelectionTargetMissing
			input.ContextError = context.Canceled
		}, task.OutcomePartial, task.FailureUsage, false},
		{"spoofed selection error without reason does not prove missing selection", func(input *SettlementInput) {
			input.Result.Outcome = transfer.DirectTreeOutcomePartial
			input.Result.SelectionResolutionFailure = spoofedMissingSelectionError{}
		}, task.OutcomePartial, task.FailureLocal, false},
		{"sentinel selection error without reason does not prove missing selection", func(input *SettlementInput) {
			input.Result.Outcome = transfer.DirectTreeOutcomePartial
			input.Result.SelectionResolutionFailure = transfer.ErrSelectionTargetMissing
		}, task.OutcomePartial, task.FailureLocal, false},
		{"inexact complete discovery does not prove missing selection", func(input *SettlementInput) {
			input.Result.Outcome = transfer.DirectTreeOutcomePartial
			input.Result.SelectionFailureReason = transfer.SelectionFailureTargetMissing
			input.Result.SelectionResolutionFailure = fmt.Errorf("selection wrapper: %w", transfer.ErrSelectionTargetMissing)
			input.Result.Progress.CountersExact = false
		}, task.OutcomePartial, task.FailureLocal, false},
		{"failed discovery does not prove missing selection", func(input *SettlementInput) {
			input.Result.Outcome = transfer.DirectTreeOutcomePartial
			input.Result.SelectionFailureReason = transfer.SelectionFailureTargetMissing
			input.Result.SelectionResolutionFailure = transfer.ErrSelectionTargetMissing
			input.Result.Progress.Discovery = transfer.DiscoveryFailed
		}, task.OutcomePartial, task.FailureLocal, false},
		{"open discovery does not prove missing selection", func(input *SettlementInput) {
			input.Result.Outcome = transfer.DirectTreeOutcomePartial
			input.Result.SelectionFailureReason = transfer.SelectionFailureTargetMissing
			input.Result.SelectionResolutionFailure = transfer.ErrSelectionTargetMissing
			input.Result.Progress.Discovery = transfer.DiscoveryOpen
		}, task.OutcomePartial, task.FailureLocal, false},
		{"drift outranks exact missing selection network and cancel", func(input *SettlementInput) {
			input.Result.Outcome = transfer.DirectTreeOutcomePartial
			input.Result.SelectionFailureReason = transfer.SelectionFailureTargetMissing
			input.Result.SelectionResolutionFailure = transfer.ErrSelectionTargetMissing
			input.Result.SourceDriftFault = sourceDrift
			input.RuntimeError = opaqueCanaryError{"relay-token-canary"}
			input.ContextError = context.Canceled
		}, task.OutcomePartial, task.FailureSourceDrift, true},
		{"drift outranks network and cancel", func(input *SettlementInput) {
			input.Result.Outcome = transfer.DirectTreeOutcomePaused
			input.Result.SourceDriftFault = sourceDrift
			input.Result.SourceDriftFailure = opaqueCanaryError{"catalog/path/canary"}
			input.RuntimeError = opaqueCanaryError{"relay-token-canary"}
			input.ContextError = context.Canceled
		}, task.OutcomePaused, task.FailureSourceDrift, true},
		{"session fault is network", func(input *SettlementInput) {
			input.Result.Outcome = transfer.DirectTreeOutcomePaused
			input.Result.TerminationFault = sessionTerminal
		}, task.OutcomePaused, task.FailureNetwork, false},
		{"runtime failure outranks cancel", func(input *SettlementInput) {
			input.Result.Outcome = transfer.DirectTreeOutcomeFailed
			input.RuntimeError = opaqueCanaryError{"provider-url-canary"}
			input.ContextError = context.Canceled
		}, task.OutcomeFailed, task.FailureNetwork, false},
		{"caller cancel is local exit", func(input *SettlementInput) {
			input.Result.Outcome = transfer.DirectTreeOutcomePaused
			input.ContextError = context.Canceled
		}, task.OutcomePaused, task.FailureLocal, false},
		{"ordinary partial remains local", func(input *SettlementInput) {
			input.Result.Outcome = transfer.DirectTreeOutcomePartial
		}, task.OutcomePartial, task.FailureLocal, false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			input := SettlementInput{Result: success, Destination: destination, Elapsed: 3 * time.Second}
			test.mutate(&input)
			result, err := Settle(input)
			if err != nil {
				t.Fatal(err)
			}
			if result.Outcome != test.wantStatus || result.FailureClass != test.wantExit || (result.FailureClass == task.FailureSourceDrift) != test.wantDrift {
				t.Fatalf("result outcome/class/drift = %d/%d/%t want %d/%d/%t", result.Outcome, result.FailureClass, (result.FailureClass == task.FailureSourceDrift), test.wantStatus, test.wantExit, test.wantDrift)
			}
			failure, classified := errors.AsType[Failure](result.Err)
			if !result.Settlement.Valid() || classified != (test.wantStatus != task.OutcomeSuccess) || classified && failure.Error() == "" {
				t.Fatalf("settlement lost structured failure: %+v", result)
			}
		})
	}
}

func TestReceiveFailureRetainsTypedReasonWithoutLowLevelCause(t *testing.T) {
	fault, err := transferfault.NewSource(transferfault.ScopeFileLocal, transferfault.SourceRevisionChanged)
	if err != nil {
		t.Fatal(err)
	}
	for _, reason := range []Failure{
		{Code: FailureInvalidInput},
		{Local: LocalDestinationCollision},
		{Fault: fault},
		{Interruption: transfer.TransferInterruptionCanceled},
		{Cause: context.Canceled},
		{},
	} {
		if reason.Error() == "" || !errors.Is(reason, reason.Cause) && reason.Cause != nil {
			t.Fatalf("failure cannot be inspected: %+v", reason)
		}
		completed := settlePreparationFailure(stepInvalidRequest, reason, nil, cleanupErrors{})
		retained, ok := errors.AsType[Failure](completed.Err)
		if !ok || retained != reason || completed.Outcome != task.OutcomeFailed || completed.FailureClass != task.FailureUsage || !completed.Settlement.Valid() {
			t.Fatalf("typed failure changed: %+v", completed)
		}
	}
}

func TestReceiveSettlementRetainsSelectedReasonAndDiagnosticCauses(t *testing.T) {
	fault, err := transferfault.NewSource(transferfault.ScopeFileLocal, transferfault.SourceRevisionChanged)
	if err != nil {
		t.Fatal(err)
	}
	admission, runtime, connection := errors.New("admission"), errors.New("runtime"), errors.New("connection")
	cleanup, termination, settlement := errors.New("cleanup"), errors.New("termination"), errors.New("settlement")
	selection, source := errors.New("selection"), errors.New("source")

	base := SettlementInput{
		Result: transfer.JobResult{Outcome: transfer.DirectTreeOutcomePaused, SourceDriftFault: fault,
			TerminationCause: termination, SettlementFailure: settlement, SelectionResolutionFailure: selection, SourceDriftFailure: source},
		AdmissionError: admission, RuntimeError: runtime, ConnectionError: connection, ContextError: context.Canceled,
	}
	result, err := Settle(base)
	failure, classified := errors.AsType[Failure](result.Err)
	if err != nil || !classified || failure.Fault != fault || result.Outcome != task.OutcomePaused || result.FailureClass != task.FailureSourceDrift || result.CleanupError != nil {
		t.Fatalf("settlement changed selected failure: %+v, %v", result, err)
	}
	for _, cause := range []error{admission, runtime, connection, context.Canceled, termination, settlement, selection, source} {
		if !errors.Is(result.Err, cause) {
			t.Fatalf("settlement lost diagnostic %v: %v", cause, result.Err)
		}
	}

	withCleanupInput := base
	withCleanupInput.OutputCleanupError = cleanup
	withCleanup, err := Settle(withCleanupInput)
	cleanupFailure, hasCleanupFailure := errors.AsType[Failure](withCleanup.Err)
	if err != nil || !hasCleanupFailure || cleanupFailure.Fault != fault ||
		withCleanup.Outcome != task.OutcomeFailed || withCleanup.FailureClass != task.FailureSourceDrift ||
		errors.Is(withCleanup.Err, cleanup) || withCleanup.CleanupError != cleanup || withCleanup.CleanupClass != task.FailureLocal ||
		!withCleanup.Settlement.Valid() ||
		!withCleanup.Value.Recovery.NeedsInspection() ||
		withCleanup.Value.Recovery.SourceDrift != SourceDriftPartial {
		t.Fatalf("cleanup settlement lost primary failure or orthogonal drift: %+v failure=%+v err=%v", withCleanup, cleanupFailure, err)
	}
	for _, cause := range []error{admission, runtime, connection, context.Canceled, termination, settlement, selection, source} {
		if !errors.Is(withCleanup.Err, cause) {
			t.Fatalf("cleanup settlement lost diagnostic %v: %v", cause, withCleanup.Err)
		}
	}
}

func successfulJobResult(t *testing.T) transfer.JobResult {
	t.Helper()
	settlement, err := transfer.NewDirectTreeSettlement(transfer.DirectTreeSettlementSuccess)
	if err != nil {
		t.Fatal(err)
	}
	return transfer.JobResult{
		Outcome: transfer.DirectTreeOutcomeSuccess, Settlement: settlement,
		SucceededFiles: 2,
		Progress: transfer.ReceiveProgressSnapshot{
			DiscoveredFiles: 2, DiscoveredBytes: 100,
			PublishedFiles: 2, PublishedBytes: 100,
			VerifiedBytes: 100, NewlyVerifiedBytes: 60,
			FileOutcomes: transfer.FileOutcomeSummary{DownloadedFiles: 1, ResumedFiles: 1},
			Discovery:    transfer.DiscoveryComplete, CountersExact: true,
		},
	}
}

func peerSessionTerminalError(t *testing.T, code uint16) error {
	t.Helper()
	body, err := protocolsession.EncodeSessionTerminal(protocolsession.SessionTerminal{Code: code, Message: "Sender closed"})
	if err != nil {
		t.Fatal(err)
	}
	message, err := protocolsession.NewMessage(protocolsession.MessageSessionTerminal, nil, body)
	if err != nil {
		t.Fatal(err)
	}
	return fmt.Errorf("pump failed: %w", protocolsession.NewPeerSessionTerminalError(message))
}

func TestReceiveSettlementSeparatesStopEvidenceFromPrimaryFailure(t *testing.T) {
	sessionTerminal, err := transferfault.NewSession(transferfault.ScopeSessionTerminal, transferfault.SessionTransport)
	if err != nil {
		t.Fatal(err)
	}
	outputPause, err := transferfault.NewSession(transferfault.ScopeOutputPause, transferfault.SessionTransport)
	if err != nil {
		t.Fatal(err)
	}
	outputContract, err := transferfault.NewOutput(transferfault.ScopeOutputPause, transferfault.OutputContract)
	if err != nil {
		t.Fatal(err)
	}
	sourceDrift, err := transferfault.NewSource(transferfault.ScopeFileLocal, transferfault.SourceRevisionChanged)
	if err != nil {
		t.Fatal(err)
	}
	outputIO, err := transferfault.NewOutput(transferfault.ScopeOutputPause, transferfault.OutputStateIO)
	if err != nil {
		t.Fatal(err)
	}
	peerStop := peerSessionTerminalError(t, session.SessionStoppedCode)
	tests := []struct {
		name      string
		mutate    func(*SettlementInput)
		wantStop  ShareStopSource
		wantCode  FailureCode
		wantFault transferfault.Fault
	}{
		{"sender terminal", func(input *SettlementInput) {
			input.RuntimeError = peerStop
		}, ShareStopSender, FailureShareStopped, transferfault.Fault{}},
		{"aggregate relay stop during an output pause", func(input *SettlementInput) {
			input.Result.TerminationFault = outputPause
			input.Result.TerminationCause = relayset.ErrReceiverShareStopped
		}, ShareStopRelays, FailureShareStopped, transferfault.Fault{}},
		{"sender stop surfacing as a dependency contract", func(input *SettlementInput) {
			input.Result.TerminationFault = transferfault.DependencyContractFault()
			input.RuntimeError = peerStop
		}, ShareStopSender, FailureShareStopped, transferfault.Fault{}},
		{"output contract keeps precedence", func(input *SettlementInput) {
			input.Result.SettlementFault = outputContract
			input.RuntimeError = peerStop
		}, ShareStopSender, 0, outputContract},
		{"output interruption keeps precedence", func(input *SettlementInput) {
			input.Result.TerminationFault = outputIO
			input.ConnectionError = relayset.ErrReceiverShareStopped
		}, ShareStopRelays, 0, outputIO},
		{"source drift keeps precedence", func(input *SettlementInput) {
			input.Result.SourceDriftFault = sourceDrift
			input.RuntimeError = peerStop
		}, ShareStopSender, 0, sourceDrift},
		{"one stopped relay", func(input *SettlementInput) {
			input.ConnectionError = &relayv2.RelayError{Code: v2.ErrorStopped}
		}, ShareStopUnconfirmed, 0, sessionTerminal},
		{"other peer terminal", func(input *SettlementInput) {
			input.RuntimeError = peerSessionTerminalError(t, protocolsession.SessionTerminalCodeLast-1)
		}, ShareStopUnconfirmed, 0, sessionTerminal},
		{"transport failure", func(input *SettlementInput) {
			input.RuntimeError = opaqueCanaryError{"relay-token-canary"}
		}, ShareStopUnconfirmed, 0, sessionTerminal},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			input := SettlementInput{Result: successfulJobResult(t)}
			input.Result.Outcome = transfer.DirectTreeOutcomePaused
			input.Result.TerminationFault = sessionTerminal
			test.mutate(&input)
			result, err := Settle(input)
			if err != nil {
				t.Fatal(err)
			}
			failure, ok := errors.AsType[Failure](result.Err)
			if !ok || failure.Code != test.wantCode || failure.Fault != test.wantFault {
				t.Fatalf("failure = %+v, want code %d fault %v", failure, test.wantCode, test.wantFault)
			}
			wantRetry := test.wantStop == ShareStopUnconfirmed
			recovery := result.Value.Recovery
			if recovery.ShareStop != test.wantStop || recovery.Retryable() != wantRetry ||
				(result.Outcome == task.OutcomePaused) != wantRetry {
				t.Fatalf("recovery = %+v outcome=%d, want stop %v retryable %t", recovery, result.Outcome, test.wantStop, wantRetry)
			}
			if input.RuntimeError != nil && !errors.Is(result.Err, input.RuntimeError) {
				t.Fatal("settlement dropped the diagnostic runtime cause")
			}
		})
	}
}

func TestPreparationFailureAfterConfirmedRelayStop(t *testing.T) {
	cause := fmt.Errorf("join: %w", relayset.ErrReceiverShareStopped)
	cleanupErr := errors.New("lease release failed")
	for _, cleanup := range []error{nil, cleanupErr} {
		completed := settlePreparationFailure(stepNetworkFailure, Failure{Cause: cause}, nil, cleanupErrors{output: cleanup})
		failure, ok := errors.AsType[Failure](completed.Err)
		if recovery := completed.Value.Recovery; !ok || recovery.ShareStop != ShareStopRelays ||
			recovery.Retryable() || !errors.Is(completed.Err, cause) ||
			failure.Code != FailureShareStopped || completed.FailureClass != task.FailureNetwork {
			t.Fatalf("settled preparation = %+v failure=%+v", completed, failure)
		}
		if cleanup != nil && (errors.Is(completed.Err, cleanup) || !errors.Is(completed.CleanupError, cleanup) ||
			completed.CleanupClass != task.FailureLocal || !completed.Settlement.Valid() || !completed.Value.Recovery.NeedsInspection()) {
			t.Fatalf("cleanup failure lost orthogonal state: completed=%+v cleanup=%v", completed, cleanup)
		}
	}
}

func TestReceiveSettlementRetainsValidNameAdjustmentsAndRejectsInvalid(t *testing.T) {
	adjustments := output.NameAdjustmentSummary{
		Count: 2,
		Samples: []output.NameAdjustment{
			{LogicalPath: "CON.txt", PhysicalPath: "entry-CON.windshare-01.txt"},
			{LogicalPath: "12:30.log", PhysicalPath: "12-30.windshare-02.log"},
		},
	}
	settled, err := Settle(SettlementInput{
		Result:          successfulJobResult(t),
		Destination:     "C:/downloads/project",
		NameAdjustments: adjustments,
	})
	if err != nil {
		t.Fatal(err)
	}
	if settled.Outcome != task.OutcomeSuccess || settled.FailureClass != task.FailureNone {
		t.Fatalf("name adjustments degraded outcome: %+v", settled)
	}
	adjustments.Samples[0].LogicalPath = "mutated"
	if settled.Value.NameAdjustments.Count != 2 || len(settled.Value.NameAdjustments.Samples) != 2 ||
		settled.Value.NameAdjustments.Samples[0].LogicalPath != "CON.txt" {
		t.Fatalf("settled adjustments = %+v", settled.Value.NameAdjustments)
	}

	if _, err := Settle(SettlementInput{
		Result:          successfulJobResult(t),
		NameAdjustments: output.NameAdjustmentSummary{Count: 1},
	}); !errors.Is(err, ErrInvalidResult) {
		t.Fatalf("invalid adjustments err = %v, want ErrInvalidResult", err)
	}
}

func TestReceiveSettlementRejectsInvalidFileInterruption(t *testing.T) {
	for _, valid := range []transfer.TransferInterruption{
		0,
		transfer.TransferInterruptionCanceled,
		transfer.TransferInterruptionDeadline,
	} {
		result := successfulJobResult(t)
		result.Outcome = transfer.DirectTreeOutcomePaused
		result.Files = []transfer.FileJobFailure{{Path: "dir/file.bin", Interruption: valid}}
		if _, err := Settle(SettlementInput{Result: result}); err != nil {
			t.Fatalf("valid file interruption %v rejected: %v", valid, err)
		}
	}

	invalid := successfulJobResult(t)
	invalid.Outcome = transfer.DirectTreeOutcomePaused
	invalid.Files = []transfer.FileJobFailure{{Path: "dir/file.bin", Interruption: transfer.TransferInterruption(99)}}
	if _, err := Settle(SettlementInput{Result: invalid}); !errors.Is(err, ErrInvalidResult) {
		t.Fatalf("invalid file interruption err = %v, want ErrInvalidResult", err)
	}

	invalidSelection := successfulJobResult(t)
	invalidSelection.Outcome = transfer.DirectTreeOutcomePartial
	invalidSelection.SelectionFailureReason = transfer.SelectionFailureReason(99)
	if _, err := Settle(SettlementInput{Result: invalidSelection}); !errors.Is(err, ErrInvalidResult) {
		t.Fatalf("invalid selection failure reason err = %v, want ErrInvalidResult", err)
	}

	if _, err := Settle(SettlementInput{
		Result:     successfulJobResult(t),
		Retirement: output.OperationRetirement(99),
	}); !errors.Is(err, ErrInvalidResult) {
		t.Fatalf("invalid retirement err = %v, want ErrInvalidResult", err)
	}
}

func TestReceiveSettlementPreservesReplacementCauseOnlyForTerminalSessionTransport(t *testing.T) {
	sessionTransport, err := transferfault.NewSession(transferfault.ScopeSessionTerminal, transferfault.SessionTransport)
	if err != nil {
		t.Fatal(err)
	}
	sessionPause, err := transferfault.NewSession(transferfault.ScopeOutputPause, transferfault.SessionTransport)
	if err != nil {
		t.Fatal(err)
	}
	sessionProtocol, err := transferfault.NewSession(transferfault.ScopeSessionTerminal, transferfault.SessionProtocol)
	if err != nil {
		t.Fatal(err)
	}
	outputIO, err := transferfault.NewOutput(transferfault.ScopeOutputPause, transferfault.OutputStateIO)
	if err != nil {
		t.Fatal(err)
	}
	checkpointIO, err := transferfault.NewCheckpoint(transferfault.ScopeOutputPause, transferfault.CheckpointStateIO)
	if err != nil {
		t.Fatal(err)
	}
	sourceDrift, err := transferfault.NewSource(transferfault.ScopeFileLocal, transferfault.SourceRevisionChanged)
	if err != nil {
		t.Fatal(err)
	}
	waitExpired := errors.Join(relayset.ErrReceiverWaitExpired, &relayv2.RelayError{Code: v2.ErrorNotFound})
	accessDenied := &relayv2.RelayError{Code: v2.ErrorAccessDenied}
	shareStopped := errors.Join(relayset.ErrReceiverShareStopped, &relayv2.RelayError{Code: v2.ErrorStopped})

	tests := []struct {
		name            string
		mutate          func(*SettlementInput)
		wantOutcome     task.Outcome
		wantClass       task.FailureClass
		wantFault       transferfault.Fault
		wantCode        FailureCode
		wantReplacement error
		wantStop        ShareStopSource
	}{
		{
			name: "terminal session transport preserves wait expiry",
			mutate: func(input *SettlementInput) {
				input.Result.TerminationFault = sessionTransport
				input.ReplacementError = waitExpired
			},
			wantOutcome:     task.OutcomePaused,
			wantClass:       task.FailureNetwork,
			wantFault:       sessionTransport,
			wantReplacement: waitExpired,
			wantStop:        ShareStopUnconfirmed,
		},
		{
			name: "terminal session transport preserves relay access denied",
			mutate: func(input *SettlementInput) {
				input.Result.TerminationFault = sessionTransport
				input.ReplacementError = accessDenied
			},
			wantOutcome:     task.OutcomePaused,
			wantClass:       task.FailureNetwork,
			wantFault:       sessionTransport,
			wantReplacement: accessDenied,
			wantStop:        ShareStopUnconfirmed,
		},
		{
			name: "replacement share stop promotes to stopped failure",
			mutate: func(input *SettlementInput) {
				input.Result.TerminationFault = sessionTransport
				input.ReplacementError = shareStopped
			},
			wantOutcome: task.OutcomeFailed,
			wantClass:   task.FailureNetwork,
			wantCode:    FailureShareStopped,
			wantStop:    ShareStopRelays,
		},
		{
			name: "non-replacement session transport leaves replacement cause nil",
			mutate: func(input *SettlementInput) {
				input.Result.TerminationFault = sessionTransport
			},
			wantOutcome: task.OutcomePaused,
			wantClass:   task.FailureNetwork,
			wantFault:   sessionTransport,
			wantStop:    ShareStopUnconfirmed,
		},
		{
			name: "source drift dominates replacement error",
			mutate: func(input *SettlementInput) {
				input.Result.SourceDriftFault = sourceDrift
				input.Result.TerminationFault = sessionTransport
				input.ReplacementError = waitExpired
			},
			wantOutcome: task.OutcomePaused,
			wantClass:   task.FailureSourceDrift,
			wantFault:   sourceDrift,
			wantStop:    ShareStopUnconfirmed,
		},
		{
			name: "output fault ignores replacement error and stays local",
			mutate: func(input *SettlementInput) {
				input.Result.TerminationFault = outputIO
				input.ReplacementError = waitExpired
			},
			wantOutcome: task.OutcomePaused,
			wantClass:   task.FailureLocal,
			wantFault:   outputIO,
			wantStop:    ShareStopUnconfirmed,
		},
		{
			name: "checkpoint fault ignores replacement error and stays local",
			mutate: func(input *SettlementInput) {
				input.Result.TerminationFault = checkpointIO
				input.ReplacementError = waitExpired
			},
			wantOutcome: task.OutcomePaused,
			wantClass:   task.FailureLocal,
			wantFault:   checkpointIO,
			wantStop:    ShareStopUnconfirmed,
		},
		{
			name: "settlement output fault stays local despite concurrent network errors",
			mutate: func(input *SettlementInput) {
				input.Result.SettlementFault = outputIO
				input.RuntimeError = errors.New("peer closed during finalize")
				input.ReplacementError = waitExpired
			},
			wantOutcome: task.OutcomePaused,
			wantClass:   task.FailureLocal,
			wantFault:   outputIO,
			wantStop:    ShareStopUnconfirmed,
		},
		{
			name: "checkpoint fault keeps precedence and local class over relay stop",
			mutate: func(input *SettlementInput) {
				input.Result.TerminationFault = checkpointIO
				input.ConnectionError = shareStopped
			},
			wantOutcome: task.OutcomeFailed,
			wantClass:   task.FailureLocal,
			wantFault:   checkpointIO,
			wantStop:    ShareStopRelays,
		},
		{
			name: "protocol fault ignores replacement error",
			mutate: func(input *SettlementInput) {
				input.Result.TerminationFault = sessionProtocol
				input.ReplacementError = waitExpired
			},
			wantOutcome: task.OutcomePaused,
			wantClass:   task.FailureNetwork,
			wantFault:   sessionProtocol,
			wantStop:    ShareStopUnconfirmed,
		},
		{
			name: "output-pause session transport ignores replacement error",
			mutate: func(input *SettlementInput) {
				input.Result.TerminationFault = sessionPause
				input.ReplacementError = waitExpired
			},
			wantOutcome: task.OutcomePaused,
			wantClass:   task.FailureNetwork,
			wantFault:   sessionPause,
			wantStop:    ShareStopUnconfirmed,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			input := SettlementInput{Result: successfulJobResult(t)}
			input.Result.Outcome = transfer.DirectTreeOutcomePaused
			tc.mutate(&input)
			settled, settleErr := Settle(input)
			if settleErr != nil {
				t.Fatal(settleErr)
			}
			failure, ok := errors.AsType[Failure](settled.Err)
			if !ok {
				t.Fatalf("missing typed Failure in %v", settled.Err)
			}
			if settled.Outcome != tc.wantOutcome || settled.FailureClass != tc.wantClass ||
				failure.Fault != tc.wantFault || failure.Code != tc.wantCode ||
				settled.Value.Recovery.ShareStop != tc.wantStop {
				t.Fatalf("settled=(outcome=%d class=%d stop=%d failure=%+v), want=(outcome=%d class=%d stop=%d fault=%v code=%d)",
					settled.Outcome, settled.FailureClass, settled.Value.Recovery.ShareStop, failure,
					tc.wantOutcome, tc.wantClass, tc.wantStop, tc.wantFault, tc.wantCode)
			}
			if tc.wantReplacement == nil {
				if failure.ReplacementCause != nil {
					t.Fatalf("unexpected ReplacementCause = %v", failure.ReplacementCause)
				}
			} else if failure.ReplacementCause != tc.wantReplacement || !errors.Is(failure, tc.wantReplacement) {
				t.Fatalf("ReplacementCause = %v, want %v", failure.ReplacementCause, tc.wantReplacement)
			}
			if input.ReplacementError != nil && !errors.Is(settled.Err, input.ReplacementError) {
				t.Fatalf("settlement dropped replacement diagnostic %v", input.ReplacementError)
			}
		})
	}
}

func TestPreparationReplacementFailureClassifiesNetworkAndShareStopPrecedence(t *testing.T) {
	sessionTransport, err := transferfault.NewSession(transferfault.ScopeSessionTerminal, transferfault.SessionTransport)
	if err != nil {
		t.Fatal(err)
	}
	outputIO, err := transferfault.NewOutput(transferfault.ScopeOutputPause, transferfault.OutputStateIO)
	if err != nil {
		t.Fatal(err)
	}

	observation := getObservation{observationState: &observationState{}}
	if step := reportGetOutputAdmissionFailure(observation, "", transferfault.Wrap(sessionTransport, relayset.ErrReceiverWaitExpired)); step != stepNetworkFailure {
		t.Fatalf("session transport admission step = %v, want stepNetworkFailure", step)
	}
	if step := reportGetOutputAdmissionFailure(observation, "", transferfault.Wrap(outputIO, errors.New("disk full"))); step != stepLocalFailure {
		t.Fatalf("output admission step = %v, want stepLocalFailure", step)
	}

	// Share stop confirmed via ReplacementCause must clear Fault/ReplacementCause
	// so FailureShareStopped owns precedence over SessionTransport.
	stopped := settlePreparationFailure(stepNetworkFailure, Failure{
		Fault:            sessionTransport,
		ReplacementCause: relayset.ErrReceiverShareStopped,
		Cause:            transferfault.Wrap(sessionTransport, relayset.ErrReceiverShareStopped),
	}, nil, cleanupErrors{})
	failure, ok := errors.AsType[Failure](stopped.Err)
	if !ok || failure.Code != FailureShareStopped || failure.Fault.Valid() || failure.ReplacementCause != nil ||
		stopped.FailureClass != task.FailureNetwork || stopped.Value.Recovery.ShareStop != ShareStopRelays {
		t.Fatalf("stopped preparation failure = %+v (failure=%+v)", stopped, failure)
	}

	// Failure.Unwrap must expose both Cause and ReplacementCause when both are set.
	primaryCause := errors.New("primary transport cause")
	replacementCause := errors.New("replacement cause")
	combined := Failure{Fault: sessionTransport, Cause: primaryCause, ReplacementCause: replacementCause}
	if !errors.Is(combined, primaryCause) || !errors.Is(combined, replacementCause) {
		t.Fatalf("combined Failure lost unwrapped cause: primary=%v replacement=%v",
			errors.Is(combined, primaryCause), errors.Is(combined, replacementCause))
	}
}

func TestEnrichPreparationFailurePreservesNetworkEvidenceAndLocalPrecedence(t *testing.T) {
	sessionTransport, err := transferfault.NewSession(transferfault.ScopeSessionTerminal, transferfault.SessionTransport)
	if err != nil {
		t.Fatal(err)
	}
	outputIO, err := transferfault.NewOutput(transferfault.ScopeOutputPause, transferfault.OutputStateIO)
	if err != nil {
		t.Fatal(err)
	}
	sealedOutputErr, ok := output.SealFailure(errors.New("disk full"), output.FailureDiagnostic{Stage: output.FailureCreate})
	if !ok {
		t.Fatal("failed to seal output diagnostic")
	}
	waitExpired := errors.Join(relayset.ErrReceiverWaitExpired, &relayv2.RelayError{Code: v2.ErrorNotFound})
	shareStopped := errors.Join(relayset.ErrReceiverShareStopped, &relayv2.RelayError{Code: v2.ErrorStopped})
	peerStop := peerSessionTerminalError(t, session.SessionStoppedCode)

	tests := []struct {
		name            string
		step            stepOutcome
		failure         Failure
		evidence        preparationFailureEvidence
		wantClass       task.FailureClass
		wantCode        FailureCode
		wantLocal       LocalFailure
		wantFault       transferfault.Fault
		wantReplacement error
		wantStop        ShareStopSource
	}{
		{
			name:      "terminal session transport boundary promotes replacement cause",
			step:      stepNetworkFailure,
			failure:   Failure{Cause: transferfault.Wrap(sessionTransport, waitExpired)},
			evidence:  preparationFailureEvidence{replacementErr: waitExpired},
			wantClass: task.FailureNetwork,
			wantFault: sessionTransport, wantReplacement: waitExpired,
			wantStop: ShareStopUnconfirmed,
		},
		{
			name:      "attached teardown cancel promotes replacement share stop",
			step:      stepLocalFailure,
			failure:   Failure{Cause: context.Canceled},
			evidence:  preparationFailureEvidence{replacementErr: shareStopped},
			wantClass: task.FailureNetwork,
			wantCode:  FailureShareStopped,
			wantStop:  ShareStopRelays,
		},
		{
			name:            "attached teardown cancel projects non-stop replacement under session transport",
			step:            stepLocalFailure,
			failure:         Failure{Cause: context.Canceled},
			evidence:        preparationFailureEvidence{replacementErr: waitExpired},
			wantClass:       task.FailureNetwork,
			wantFault:       sessionTransport,
			wantReplacement: waitExpired,
			wantStop:        ShareStopUnconfirmed,
		},
		{
			name:      "caller cancel does not promote non-stop replacement to network",
			step:      stepLocalFailure,
			failure:   Failure{Cause: context.Canceled},
			evidence:  preparationFailureEvidence{replacementErr: waitExpired, contextErr: context.Canceled},
			wantClass: task.FailureLocal,
			wantStop:  ShareStopUnconfirmed,
		},
		{
			name:      "p2p-only admission failure classifies network direct unavailable",
			step:      stepLocalFailure,
			failure:   Failure{Cause: session.ErrRuntimeClosed},
			evidence:  preparationFailureEvidence{admissionErr: errReceiverP2PPathUnavailable},
			wantClass: task.FailureNetwork,
			wantCode:  FailurePeerStopped,
			wantStop:  ShareStopUnconfirmed,
		},
		{
			name:      "confirmed share stop outranks p2p-only admission failure",
			step:      stepLocalFailure,
			failure:   Failure{Cause: session.ErrRuntimeClosed},
			evidence:  preparationFailureEvidence{admissionErr: errReceiverP2PPathUnavailable, peerStop: peerStop},
			wantClass: task.FailureNetwork,
			wantCode:  FailureShareStopped,
			wantStop:  ShareStopSender,
		},
		{
			name:      "caller cancel does not promote p2p-only admission failure",
			step:      stepLocalFailure,
			failure:   Failure{Cause: context.Canceled},
			evidence:  preparationFailureEvidence{admissionErr: errReceiverP2PPathUnavailable, contextErr: context.Canceled},
			wantClass: task.FailureLocal,
			wantStop:  ShareStopUnconfirmed,
		},
		{
			name:      "missing selection keeps usage precedence over replacement and admission",
			step:      stepInvalidRequest,
			failure:   Failure{Local: LocalSelectionMissing, Cause: errors.New("unmatched")},
			evidence:  preparationFailureEvidence{admissionErr: errReceiverP2PPathUnavailable, replacementErr: shareStopped},
			wantClass: task.FailureUsage,
			wantLocal: LocalSelectionMissing,
			wantStop:  ShareStopUnconfirmed,
		},
		{
			name:      "typed output failure keeps local precedence over p2p-only admission",
			step:      stepLocalFailure,
			failure:   Failure{Code: FailureOutputNeedsAttention, Cause: errors.New("needs attention")},
			evidence:  preparationFailureEvidence{admissionErr: errReceiverP2PPathUnavailable},
			wantClass: task.FailureLocal,
			wantCode:  FailureOutputNeedsAttention,
			wantStop:  ShareStopUnconfirmed,
		},
		{
			name:      "destination binding keeps local precedence",
			step:      stepLocalFailure,
			failure:   Failure{Destination: "C:/downloads", Cause: errors.New("read-only")},
			evidence:  preparationFailureEvidence{admissionErr: errReceiverP2PPathUnavailable, replacementErr: waitExpired},
			wantClass: task.FailureLocal,
			wantStop:  ShareStopUnconfirmed,
		},
		{
			name:      "output boundary fault is not masked by p2p-only admission",
			step:      stepLocalFailure,
			failure:   Failure{Cause: transferfault.Wrap(outputIO, errors.New("io"))},
			evidence:  preparationFailureEvidence{admissionErr: errReceiverP2PPathUnavailable},
			wantClass: task.FailureLocal,
			wantStop:  ShareStopUnconfirmed,
		},
		{
			name:      "sealed output diagnostic is not masked by p2p-only admission",
			step:      stepLocalFailure,
			failure:   Failure{Cause: sealedOutputErr},
			evidence:  preparationFailureEvidence{admissionErr: errReceiverP2PPathUnavailable},
			wantClass: task.FailureLocal,
			wantStop:  ShareStopUnconfirmed,
		},
		{
			name:      "fs path error is not masked by p2p-only admission",
			step:      stepLocalFailure,
			failure:   Failure{Cause: &fs.PathError{Op: "open", Path: "x", Err: errors.New("denied")}},
			evidence:  preparationFailureEvidence{admissionErr: errReceiverP2PPathUnavailable},
			wantClass: task.FailureLocal,
			wantStop:  ShareStopUnconfirmed,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			step, enriched := enrichPreparationFailure(tc.step, tc.failure, tc.evidence)
			completed := settlePreparationFailure(step, enriched, tc.evidence.contextErr, cleanupErrors{})
			failure, ok := errors.AsType[Failure](completed.Err)
			if !ok {
				t.Fatalf("missing typed Failure in %v", completed.Err)
			}
			if completed.FailureClass != tc.wantClass ||
				failure.Code != tc.wantCode ||
				failure.Local != tc.wantLocal ||
				failure.Fault != tc.wantFault ||
				completed.Value.Recovery.ShareStop != tc.wantStop {
				t.Fatalf("settled=(class=%d stop=%d failure=%+v), want=(class=%d stop=%d code=%d local=%d fault=%v)",
					completed.FailureClass, completed.Value.Recovery.ShareStop, failure,
					tc.wantClass, tc.wantStop, tc.wantCode, tc.wantLocal, tc.wantFault)
			}
			if tc.wantReplacement == nil {
				if failure.ReplacementCause != nil {
					t.Fatalf("unexpected ReplacementCause = %v", failure.ReplacementCause)
				}
			} else if failure.ReplacementCause != tc.wantReplacement || !errors.Is(completed.Err, tc.wantReplacement) {
				t.Fatalf("ReplacementCause = %v, want %v", failure.ReplacementCause, tc.wantReplacement)
			}
		})
	}
}

func TestPreparationSourceChangedPreservesDriftAndNonRetryability(t *testing.T) {
	catalogStale, err := transferfault.NewCatalog(transferfault.ScopeDirectoryLocal, transferfault.CatalogDirectoryStale)
	if err != nil {
		t.Fatal(err)
	}
	catalogUnavailable, err := transferfault.NewCatalog(transferfault.ScopeDirectoryLocal, transferfault.CatalogUnavailable)
	if err != nil {
		t.Fatal(err)
	}
	peerStop := peerSessionTerminalError(t, session.SessionStoppedCode)

	t.Run("boundary and raw directory stale classify as non-retryable source drift", func(t *testing.T) {
		causes := []struct {
			name string
			err  error
		}{
			{
				name: "boundary catalog stale",
				err:  transferfault.Wrap(catalogStale, errors.New("stale directory")),
			},
			{
				name: "raw continuation ErrDirectoryStale",
				err:  fmt.Errorf("replay failed: %w", catalog.ErrDirectoryStale),
			},
		}
		for _, tc := range causes {
			t.Run(tc.name, func(t *testing.T) {
				observation := getObservation{observationState: &observationState{}}
				step := reportGetOutputAdmissionFailure(observation, "", tc.err)
				if step != stepSourceDrift {
					t.Fatalf("step = %v, want stepSourceDrift", step)
				}
				snapshot := observation.failureSnapshot()
				if snapshot.Fault != catalogStale {
					t.Fatalf("snapshot.Fault = %v, want %v", snapshot.Fault, catalogStale)
				}
				step, enriched := enrichPreparationFailure(step, snapshot, preparationFailureEvidence{
					admissionErr: errReceiverP2PPathUnavailable,
				})
				completed := settlePreparationFailure(step, enriched, nil, cleanupErrors{})
				failure, ok := errors.AsType[Failure](completed.Err)
				if !ok {
					t.Fatalf("missing typed Failure in %v", completed.Err)
				}
				rec := completed.Value.Recovery
				if completed.FailureClass != task.FailureSourceDrift ||
					failure.Fault != catalogStale ||
					failure.Code != 0 ||
					rec.SourceDrift != SourceDriftExhausted ||
					!rec.SourceExhausted() ||
					!rec.NeedsNewLink() ||
					rec.Retryable() {
					t.Fatalf("settled=(class=%d failure=%+v recovery=%+v)", completed.FailureClass, failure, rec)
				}
			})
		}
	})

	t.Run("non-stale catalog fault remains local retryable preparation failure", func(t *testing.T) {
		observation := getObservation{observationState: &observationState{}}
		step := reportGetOutputAdmissionFailure(observation, "", transferfault.Wrap(catalogUnavailable, errors.New("permission")))
		if step != stepLocalFailure {
			t.Fatalf("step = %v, want stepLocalFailure", step)
		}
		completed := settlePreparationFailure(step, observation.failureSnapshot(), nil, cleanupErrors{})
		rec := completed.Value.Recovery
		if completed.FailureClass != task.FailureLocal ||
			rec.SourceDrift != SourceDriftNone ||
			rec.NeedsNewLink() ||
			!rec.Retryable() {
			t.Fatalf("settled=(class=%d recovery=%+v)", completed.FailureClass, rec)
		}
	})

	t.Run("share stop and cleanup failures stay orthogonal to preparation source drift", func(t *testing.T) {
		observation := getObservation{observationState: &observationState{}}
		step := reportGetOutputAdmissionFailure(observation, "", transferfault.Wrap(catalogStale, errors.New("stale")))
		step, enriched := enrichPreparationFailure(step, observation.failureSnapshot(), preparationFailureEvidence{
			peerStop: peerStop,
		})
		stopped := settlePreparationFailure(step, enriched, nil, cleanupErrors{})
		failure, ok := errors.AsType[Failure](stopped.Err)
		if !ok || stopped.FailureClass != task.FailureSourceDrift || failure.Fault != catalogStale ||
			stopped.Value.Recovery.ShareStop != ShareStopSender ||
			stopped.Value.Recovery.SourceDrift != SourceDriftExhausted ||
			stopped.Value.Recovery.Retryable() {
			t.Fatalf("stopped source drift = (class=%d failure=%+v recovery=%+v)",
				stopped.FailureClass, failure, stopped.Value.Recovery)
		}

		cleanupErr := errors.New("close failed")
		cleanupFailed := settlePreparationFailure(step, enriched, nil, cleanupErrors{output: cleanupErr})
		cleanupFailure, hasFailure := errors.AsType[Failure](cleanupFailed.Err)
		if !hasFailure || cleanupFailure.Fault != catalogStale ||
			cleanupFailed.Outcome != task.OutcomeFailed ||
			cleanupFailed.FailureClass != task.FailureSourceDrift ||
			errors.Is(cleanupFailed.Err, cleanupErr) ||
			!errors.Is(cleanupFailed.CleanupError, cleanupErr) ||
			cleanupFailed.CleanupClass != task.FailureLocal ||
			!cleanupFailed.Settlement.Valid() ||
			!cleanupFailed.Value.Recovery.NeedsInspection() ||
			cleanupFailed.Value.Recovery.SourceDrift != SourceDriftExhausted ||
			cleanupFailed.Value.Recovery.ShareStop != ShareStopSender ||
			cleanupFailed.Value.Recovery.Retryable() ||
			cleanupFailed.Value.Recovery.RetryableAfterInspection() {
			t.Fatalf("cleanup source drift = (class=%d failure=%+v recovery=%+v)",
				cleanupFailed.FailureClass, cleanupFailure, cleanupFailed.Value.Recovery)
		}
	})
}

func TestSettleContractFaultTakesPrecedenceOverFileOutcomes(t *testing.T) {
	outputContract, err := transferfault.NewOutput(transferfault.ScopeOutputPause, transferfault.OutputContract)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name  string
		fault transferfault.Fault
	}{
		{name: "output contract", fault: outputContract},
		{name: "dependency contract", fault: transferfault.DependencyContractFault()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			job := transfer.JobResult{
				Outcome:          transfer.DirectTreeOutcomePartial,
				TerminationFault: tc.fault,
			}
			job.Progress.FileOutcomes.CollisionFiles = 1
			settled, settleErr := Settle(SettlementInput{Result: job})
			if settleErr != nil {
				t.Fatal(settleErr)
			}
			rec := settled.Value.Recovery
			if rec.Reason != RecoveryContractFailure || !rec.NeedsInspection() ||
				rec.Retryable() || rec.RetryableAfterInspection() {
				t.Fatalf("settled recovery = %+v, want non-retryable RecoveryContractFailure with inspection", rec)
			}
		})
	}
}

func TestSettleAndPreparationPreserveUntypedCausesAndDeadlinesOverCleanupError(t *testing.T) {
	cleanupErr := errors.New("output cleanup failed")

	t.Run("untyped TerminationCause stays primary over CleanupError", func(t *testing.T) {
		termErr := errors.New("stream reset")
		settled, err := Settle(SettlementInput{
			Result: transfer.JobResult{
				Outcome:          transfer.DirectTreeOutcomePaused,
				TerminationCause: termErr,
			},
			OutputCleanupError: cleanupErr,
		})
		if err != nil {
			t.Fatal(err)
		}
		failure, hasFailure := errors.AsType[Failure](settled.Err)
		if !hasFailure || !errors.Is(failure, termErr) || errors.Is(settled.Err, cleanupErr) ||
			!errors.Is(settled.CleanupError, cleanupErr) || settled.CleanupClass != task.FailureLocal ||
			settled.Outcome != task.OutcomeFailed || settled.FailureClass != task.FailureLocal ||
			!settled.Settlement.Valid() || !settled.Value.Recovery.NeedsInspection() {
			t.Fatalf("untyped TerminationCause settled = %+v failure=%+v", settled, failure)
		}
	})

	t.Run("untyped SettlementFailure stays primary over CleanupError", func(t *testing.T) {
		settleCause := errors.New("journal fsync failed")
		settled, err := Settle(SettlementInput{
			Result: transfer.JobResult{
				Outcome:           transfer.DirectTreeOutcomePaused,
				SettlementFailure: settleCause,
			},
			OutputCleanupError: cleanupErr,
		})
		if err != nil {
			t.Fatal(err)
		}
		failure, hasFailure := errors.AsType[Failure](settled.Err)
		if !hasFailure || !errors.Is(failure, settleCause) || errors.Is(settled.Err, cleanupErr) ||
			!errors.Is(settled.CleanupError, cleanupErr) || settled.CleanupClass != task.FailureLocal ||
			settled.Outcome != task.OutcomeFailed || settled.FailureClass != task.FailureLocal ||
			!settled.Settlement.Valid() || !settled.Value.Recovery.NeedsInspection() {
			t.Fatalf("untyped SettlementFailure settled = %+v failure=%+v", settled, failure)
		}
	})

	t.Run("TransferInterruptionDeadline stays primary over CleanupError", func(t *testing.T) {
		settled, err := Settle(SettlementInput{
			Result: transfer.JobResult{
				Outcome:                 transfer.DirectTreeOutcomePaused,
				TerminationInterruption: transfer.TransferInterruptionDeadline,
				TerminationCause:        context.DeadlineExceeded,
			},
			ContextError:       context.DeadlineExceeded,
			OutputCleanupError: cleanupErr,
		})
		if err != nil {
			t.Fatal(err)
		}
		failure, hasFailure := errors.AsType[Failure](settled.Err)
		if !hasFailure || failure.Interruption != transfer.TransferInterruptionDeadline ||
			errors.Is(settled.Err, cleanupErr) || !errors.Is(settled.CleanupError, cleanupErr) ||
			settled.CleanupClass != task.FailureLocal || settled.Outcome != task.OutcomeFailed ||
			settled.FailureClass != task.FailureLocal || !settled.Settlement.Valid() ||
			!settled.Value.Recovery.NeedsInspection() {
			t.Fatalf("deadline interruption settled = %+v failure=%+v", settled, failure)
		}
	})

	t.Run("preparation cancellation yields Err while preparation deadline stays primary", func(t *testing.T) {
		canceled := settlePreparationFailure(stepLocalFailure, Failure{Cause: context.Canceled}, context.Canceled, cleanupErrors{output: cleanupErr})
		if canceled.Err != nil || canceled.Outcome != task.OutcomeFailed || canceled.FailureClass != task.FailureLocal ||
			!errors.Is(canceled.CleanupError, cleanupErr) || canceled.CleanupClass != task.FailureLocal ||
			!canceled.Settlement.Valid() || !canceled.Value.Recovery.NeedsInspection() {
			t.Fatalf("canceled preparation = %+v, want nil Err with orthogonal CleanupError", canceled)
		}

		timedOut := settlePreparationFailure(stepLocalFailure, Failure{Cause: context.DeadlineExceeded}, context.DeadlineExceeded, cleanupErrors{output: cleanupErr})
		failure, hasFailure := errors.AsType[Failure](timedOut.Err)
		if !hasFailure || !errors.Is(failure, context.DeadlineExceeded) || errors.Is(timedOut.Err, cleanupErr) ||
			timedOut.Outcome != task.OutcomeFailed || timedOut.FailureClass != task.FailureLocal ||
			!errors.Is(timedOut.CleanupError, cleanupErr) || timedOut.CleanupClass != task.FailureLocal ||
			!timedOut.Settlement.Valid() || !timedOut.Value.Recovery.NeedsInspection() {
			t.Fatalf("deadline preparation = %+v failure=%+v, want deadline primary Err with orthogonal CleanupError", timedOut, failure)
		}
	})
}

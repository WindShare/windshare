package engine

import (
	"context"
	"errors"
	"testing"

	"github.com/windshare/windshare/connectivity/relayset"
	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/content"
	"github.com/windshare/windshare/core/session"
	"github.com/windshare/windshare/core/session/protocolsession"
	"github.com/windshare/windshare/core/transfer"
	transferfault "github.com/windshare/windshare/core/transfer/fault"
	"github.com/windshare/windshare/engine/internal/receive"
	"github.com/windshare/windshare/engine/output"
	v2 "github.com/windshare/windshare/relay/protocol/v2"
	"github.com/windshare/windshare/transport/relayv2"
)

func testReceivePausedFileSettlement(t *testing.T) transfer.FileSettlement {
	t.Helper()
	var share catalog.ShareInstance
	var fileID catalog.FileID
	var revision content.FileRevision
	var outputSession transfer.OutputSessionID
	var object transfer.OwnedObjectID
	share[0], fileID[0], revision[0], outputSession[0], object[0] = 1, 2, 3, 4, 5
	geometry, err := content.NewFileGeometry(uint64(catalog.MinChunkSize), catalog.MinChunkSize)
	if err != nil {
		t.Fatal(err)
	}
	descriptor, err := content.NewFileRevisionDescriptor(share, fileID, revision, geometry, catalog.ModifiedTime{})
	if err != nil {
		t.Fatal(err)
	}
	locator, err := transfer.NewPathMaterializationLocator("dir/file.bin")
	if err != nil {
		t.Fatal(err)
	}
	binding, err := transfer.NewMaterializedFileBinding(outputSession, descriptor, locator, object)
	if err != nil {
		t.Fatal(err)
	}
	checkpoint, err := transfer.VerifyRestartRanges(binding, 1, content.RangeSet{})
	if err != nil {
		t.Fatal(err)
	}
	paused, err := transfer.NewVerifiedFileSettlement(transfer.FilePaused, checkpoint)
	if err != nil {
		t.Fatal(err)
	}
	return paused
}

func TestSettleReceiveAgreesBetweenTaskFailureAndProjectedItemFailures(t *testing.T) {
	paused := testReceivePausedFileSettlement(t)
	mustFault := func(value transferfault.Fault, err error) transferfault.Fault {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
	terminalTransport := mustFault(transferfault.NewSession(transferfault.ScopeSessionTerminal, transferfault.SessionTransport))
	outputPauseTransport := mustFault(transferfault.NewSession(transferfault.ScopeOutputPause, transferfault.SessionTransport))
	outputContract := mustFault(transferfault.NewOutput(transferfault.ScopeOutputPause, transferfault.OutputContract))
	outputNoSpace := mustFault(transferfault.NewOutput(transferfault.ScopeOutputPause, transferfault.OutputNoSpace))

	peerStopBody, err := protocolsession.EncodeSessionTerminal(protocolsession.SessionTerminal{
		Code:    session.SessionStoppedCode,
		Message: "Sender stopped",
	})
	if err != nil {
		t.Fatal(err)
	}
	peerStopMsg, err := protocolsession.NewMessage(protocolsession.MessageSessionTerminal, nil, peerStopBody)
	if err != nil {
		t.Fatal(err)
	}
	peerStopErr := protocolsession.NewPeerSessionTerminalError(peerStopMsg)

	tests := []struct {
		name            string
		fileFault       transferfault.Fault
		mutate          func(*ReceiveSettlementInput)
		wantFailureCode FailureCode
		wantFileKind    ReceiveFileFailureKind
	}{
		{
			name:      "sender stop terminal",
			fileFault: terminalTransport,
			mutate: func(input *ReceiveSettlementInput) {
				input.Result.TerminationFault = terminalTransport
				input.RuntimeError = peerStopErr
			},
			wantFailureCode: FailureShareStopped,
			wantFileKind:    ReceiveFileFailureShareStopped,
		},
		{
			name:      "relay stop during output pause",
			fileFault: outputPauseTransport,
			mutate: func(input *ReceiveSettlementInput) {
				input.Result.TerminationFault = outputPauseTransport
				input.Result.TerminationCause = relayset.ErrReceiverShareStopped
			},
			wantFailureCode: FailureShareStopped,
			wantFileKind:    ReceiveFileFailureShareStopped,
		},
		{
			name:      "replacement wait timeout",
			fileFault: terminalTransport,
			mutate: func(input *ReceiveSettlementInput) {
				input.Result.TerminationFault = terminalTransport
				input.ReplacementError = errors.Join(relayset.ErrReceiverWaitExpired, &relayv2.RelayError{Code: v2.ErrorNotFound})
			},
			wantFailureCode: FailureDeadline,
			wantFileKind:    ReceiveFileFailureTimedOut,
		},
		{
			name:      "replacement relay access denied",
			fileFault: terminalTransport,
			mutate: func(input *ReceiveSettlementInput) {
				input.Result.TerminationFault = terminalTransport
				input.ReplacementError = &relayv2.RelayError{Code: v2.ErrorAccessDenied}
			},
			wantFailureCode: FailureRelayAccessDenied,
			wantFileKind:    ReceiveFileFailureTransfer,
		},
		{
			name:      "output contract aligns task and file attribution",
			fileFault: outputContract,
			mutate: func(input *ReceiveSettlementInput) {
				input.Result.TerminationFault = outputContract
			},
			wantFailureCode: FailureOutputFailed,
			wantFileKind:    ReceiveFileFailureOutput,
		},
		{
			name:      "cleanup deadline keeps relay access denied task and transfer file failure",
			fileFault: terminalTransport,
			mutate: func(input *ReceiveSettlementInput) {
				input.Result.TerminationFault = terminalTransport
				input.ReplacementError = &relayv2.RelayError{Code: v2.ErrorAccessDenied}
				input.OutputCleanupError = context.DeadlineExceeded
			},
			wantFailureCode: FailureRelayAccessDenied,
			wantFileKind:    ReceiveFileFailureTransfer,
		},
		{
			name:      "cleanup deadline keeps output no space task and output file failure",
			fileFault: outputNoSpace,
			mutate: func(input *ReceiveSettlementInput) {
				input.Result.TerminationFault = outputNoSpace
				input.OutputCleanupError = context.DeadlineExceeded
			},
			wantFailureCode: FailureOutputNoSpace,
			wantFileKind:    ReceiveFileFailureOutput,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			input := ReceiveSettlementInput{
				Result: transfer.JobResult{
					Outcome: transfer.DirectTreeOutcomePaused,
					Files: []transfer.FileJobFailure{{
						Path:       "dir/file.bin",
						Stage:      transfer.FailureBlockTransfer,
						Fault:      test.fileFault,
						Settlement: paused,
					}},
					Progress: transfer.ReceiveProgressSnapshot{
						Discovery:       transfer.DiscoveryComplete,
						CountersExact:   true,
						DiscoveredFiles: 1,
						FileOutcomes:    transfer.FileOutcomeSummary{PausedFiles: 1},
					},
				},
			}
			test.mutate(&input)
			settled, err := SettleReceive(input)
			if err != nil {
				t.Fatal(err)
			}
			failure, ok := DescribeFailure(settled.Err)
			if !ok || failure.Code != test.wantFailureCode {
				t.Fatalf("DescribeFailure(%v) = (%+v, %t), want code %q", settled.Err, failure, ok, test.wantFailureCode)
			}
			if len(settled.Value.ItemFailures.Files) != 1 || settled.Value.ItemFailures.Files[0].Kind != test.wantFileKind {
				t.Fatalf("ItemFailures.Files = %+v, want kind %q", settled.Value.ItemFailures.Files, test.wantFileKind)
			}
			projectedPause := projectReceivePause(receive.Pause{
				Recovery:     settled.Value.Recovery,
				ItemFailures: settled.Value.ItemFailures,
				Transfer:     settled.Value.Transfer,
				Cause:        settled.Err,
			})
			if projectedPause.Failure.Code != test.wantFailureCode {
				t.Fatalf("projectReceivePause Failure = %+v, want code %q", projectedPause.Failure, test.wantFailureCode)
			}
			if len(projectedPause.ItemFailures.Files) != 1 || projectedPause.ItemFailures.Files[0].Kind != test.wantFileKind {
				t.Fatalf("projectReceivePause ItemFailures = %+v, want kind %q", projectedPause.ItemFailures, test.wantFileKind)
			}
		})
	}
}

func TestSettleReceiveContractViolationsDescribeOutputFailure(t *testing.T) {
	terminalTransport, err := transferfault.NewSession(transferfault.ScopeSessionTerminal, transferfault.SessionTransport)
	if err != nil {
		t.Fatal(err)
	}
	outputContract, err := transferfault.NewOutput(transferfault.ScopeOutputPause, transferfault.OutputContract)
	if err != nil {
		t.Fatal(err)
	}
	successSettlement, err := transfer.NewDirectTreeSettlement(transfer.DirectTreeSettlementSuccess)
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name      string
		input     ReceiveSettlementInput
		wantFault transferfault.Fault
	}{
		{
			name: "retired incomplete transfer with session transport does not report session_failed",
			input: ReceiveSettlementInput{
				Result: transfer.JobResult{
					Outcome:          transfer.DirectTreeOutcomePaused,
					TerminationFault: terminalTransport,
				},
				Retirement: output.OperationRetired,
			},
		},
		{
			name: "retained nominal success failing durable publication proof does not report unexpected",
			input: ReceiveSettlementInput{
				Result: transfer.JobResult{
					Outcome:        transfer.DirectTreeOutcomeSuccess,
					Settlement:     successSettlement,
					SucceededFiles: 1,
					Progress: transfer.ReceiveProgressSnapshot{
						Discovery:       transfer.DiscoveryComplete,
						CountersExact:   true,
						DiscoveredFiles: 1,
						DiscoveredBytes: 100,
						PublishedFiles:  1,
						PublishedBytes:  99,
						VerifiedBytes:   100,
						FileOutcomes:    transfer.FileOutcomeSummary{DownloadedFiles: 1},
					},
				},
			},
		},
		{
			name: "retired OutputContract settlement fault preserves contract fault metadata",
			input: ReceiveSettlementInput{
				Result: transfer.JobResult{
					Outcome:           transfer.DirectTreeOutcomePaused,
					SettlementFault:   outputContract,
					SettlementFailure: transferfault.Wrap(outputContract, errors.New("contract violation")),
					SucceededFiles:    1,
					Progress: transfer.ReceiveProgressSnapshot{
						Discovery:       transfer.DiscoveryComplete,
						CountersExact:   true,
						DiscoveredFiles: 1,
						DiscoveredBytes: 100,
						PublishedFiles:  1,
						PublishedBytes:  100,
						VerifiedBytes:   100,
						FileOutcomes:    transfer.FileOutcomeSummary{DownloadedFiles: 1},
					},
				},
				Retirement: output.OperationRetired,
			},
			wantFault: outputContract,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			settled, settleErr := SettleReceive(tc.input)
			if settleErr != nil {
				t.Fatal(settleErr)
			}
			failure, ok := DescribeFailure(settled.Err)
			if !ok || failure.Code != FailureOutputFailed || failure.Fault != tc.wantFault ||
				settled.Outcome != OutcomeFailed || settled.FailureClass != FailureLocal ||
				settled.Value.Recovery.Reason != ReceiveRecoveryContractFailure {
				t.Fatalf("settled=(outcome=%v class=%v rec=%+v) DescribeFailure=(%+v, %t), want FailureOutputFailed fault=%v",
					settled.Outcome, settled.FailureClass, settled.Value.Recovery, failure, ok, tc.wantFault)
			}
		})
	}
}

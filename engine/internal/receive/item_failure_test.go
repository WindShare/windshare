package receive

import (
	"context"
	"errors"
	"math"
	"testing"

	"github.com/windshare/windshare/connectivity/relayset"
	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/content"
	"github.com/windshare/windshare/core/session"
	"github.com/windshare/windshare/core/session/protocolsession"
	"github.com/windshare/windshare/core/transfer"
	transferfault "github.com/windshare/windshare/core/transfer/fault"
	v2 "github.com/windshare/windshare/relay/protocol/v2"
	"github.com/windshare/windshare/transport/relayv2"
)

func testItemFailureSettlementFixtures(t *testing.T) (paused, failed, collision, ownershipBlocked, revisionConflict transfer.FileSettlement) {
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
	paused, err = transfer.NewVerifiedFileSettlement(transfer.FilePaused, checkpoint)
	if err != nil {
		t.Fatal(err)
	}
	failed, err = transfer.NewFailedFileSettlement(binding)
	if err != nil {
		t.Fatal(err)
	}
	collision, err = transfer.NewTransactionCollisionFileSettlement(binding)
	if err != nil {
		t.Fatal(err)
	}
	ref, err := transfer.NewMaterializationStateRef(binding.OutputSessionID(), binding.Locator().Digest())
	if err != nil {
		t.Fatal(err)
	}
	ownershipBlocked, err = transfer.NewTransactionItemBlockedFileSettlement(binding, ref, transfer.ItemBlockOwnershipUnknown)
	if err != nil {
		t.Fatal(err)
	}
	revisionConflict, err = transfer.NewTransactionItemBlockedFileSettlement(binding, ref, transfer.ItemBlockRevisionConflict)
	if err != nil {
		t.Fatal(err)
	}
	return paused, failed, collision, ownershipBlocked, revisionConflict
}

func mustItemFailureFault(t *testing.T) func(transferfault.Fault, error) transferfault.Fault {
	t.Helper()
	return func(value transferfault.Fault, err error) transferfault.Fault {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
}

func testItemFailurePeerStoppedError(t *testing.T) error {
	t.Helper()
	body, err := protocolsession.EncodeSessionTerminal(protocolsession.SessionTerminal{
		Code:    session.SessionStoppedCode,
		Message: "Sender stopped",
	})
	if err != nil {
		t.Fatal(err)
	}
	message, err := protocolsession.NewMessage(protocolsession.MessageSessionTerminal, nil, body)
	if err != nil {
		t.Fatal(err)
	}
	return protocolsession.NewPeerSessionTerminalError(message)
}

func TestClassifyFileFailurePrecedenceAndAttribution(t *testing.T) {
	paused, failed, collision, ownershipBlocked, revisionConflict := testItemFailureSettlementFixtures(t)
	mustFault := mustItemFailureFault(t)

	outputIO := mustFault(transferfault.NewOutput(transferfault.ScopeFileLocal, transferfault.OutputStateIO))
	outputContract := mustFault(transferfault.NewOutput(transferfault.ScopeOutputPause, transferfault.OutputContract))
	checkpointIO := mustFault(transferfault.NewCheckpoint(transferfault.ScopeOutputPause, transferfault.CheckpointStateIO))
	driftFault := mustFault(transferfault.NewSource(transferfault.ScopeFileLocal, transferfault.SourceRevisionChanged))
	staleDirFault := mustFault(transferfault.NewCatalog(transferfault.ScopeDirectoryLocal, transferfault.CatalogDirectoryStale))
	sourceUnavailable := mustFault(transferfault.NewSource(transferfault.ScopeFileLocal, transferfault.SourceUnavailable))
	sourcePermanent := mustFault(transferfault.NewSource(transferfault.ScopeFileLocal, transferfault.SourcePermanent))
	catalogUnavailable := mustFault(transferfault.NewCatalog(transferfault.ScopeDirectoryLocal, transferfault.CatalogUnavailable))
	terminalTransport := mustFault(transferfault.NewSession(transferfault.ScopeSessionTerminal, transferfault.SessionTransport))
	outputPauseTransport := mustFault(transferfault.NewSession(transferfault.ScopeOutputPause, transferfault.SessionTransport))
	fileLocalTransport := mustFault(transferfault.NewSession(transferfault.ScopeFileLocal, transferfault.SessionTransport))
	sessionProtocol := mustFault(transferfault.NewSession(transferfault.ScopeSessionTerminal, transferfault.SessionProtocol))
	dependencyContract := transferfault.DependencyContractFault()

	tests := []struct {
		name         string
		item         transfer.FileJobFailure
		shareStopped bool
		waitTimedOut bool
		want         FileFailure
	}{
		{
			name:         "item block outranks fault stop and interruption",
			item:         transfer.FileJobFailure{Path: "a", Fault: terminalTransport, Settlement: ownershipBlocked, Interruption: transfer.TransferInterruptionCanceled},
			shareStopped: true,
			want:         FileFailure{Path: "a", Kind: FileFailureItemBlocked, ItemBlock: transfer.ItemBlockOwnershipUnknown},
		},
		{
			name:         "revision conflict item block preserves reason",
			item:         transfer.FileJobFailure{Path: "a", Fault: driftFault, Settlement: revisionConflict, Interruption: transfer.TransferInterruptionDeadline},
			waitTimedOut: true,
			want:         FileFailure{Path: "a", Kind: FileFailureItemBlocked, ItemBlock: transfer.ItemBlockRevisionConflict},
		},
		{
			name:         "collision outranks fault stop and interruption",
			item:         transfer.FileJobFailure{Path: "a", Fault: outputIO, Settlement: collision, Interruption: transfer.TransferInterruptionCanceled},
			shareStopped: true,
			want:         FileFailure{Path: "a", Kind: FileFailureCollision},
		},
		{
			name:         "settlement fault outranks source changed and stop",
			item:         transfer.FileJobFailure{Path: "a", Fault: driftFault, Settlement: paused, SettlementFault: outputIO},
			shareStopped: true,
			want:         FileFailure{Path: "a", Kind: FileFailureOutput},
		},
		{
			name:         "settlement fault outranks transport stop and wait timeout",
			item:         transfer.FileJobFailure{Path: "a", Fault: terminalTransport, Settlement: paused, SettlementFault: checkpointIO},
			waitTimedOut: true,
			want:         FileFailure{Path: "a", Kind: FileFailureOutput},
		},
		{
			name:         "non-output settlement fault classifies by fault domain",
			item:         transfer.FileJobFailure{Path: "a", Fault: driftFault, Settlement: paused, SettlementFault: dependencyContract},
			shareStopped: true,
			want:         FileFailure{Path: "a", Kind: FileFailureTransfer},
		},
		{
			name:         "source revision changed outranks stop and interruption",
			item:         transfer.FileJobFailure{Path: "a", Fault: driftFault, Settlement: paused, Interruption: transfer.TransferInterruptionCanceled},
			shareStopped: true,
			want:         FileFailure{Path: "a", Kind: FileFailureSourceChanged},
		},
		{
			name:         "stale catalog directory fault counts as source changed",
			item:         transfer.FileJobFailure{Path: "a", Fault: staleDirFault, Settlement: paused},
			shareStopped: true,
			want:         FileFailure{Path: "a", Kind: FileFailureSourceChanged},
		},
		{
			name:         "stopped share attributes session-terminal transport pause",
			item:         transfer.FileJobFailure{Path: "a", Fault: terminalTransport, Settlement: paused},
			shareStopped: true,
			want:         FileFailure{Path: "a", Kind: FileFailureShareStopped},
		},
		{
			name:         "stopped share attributes output-pause transport exhaustion",
			item:         transfer.FileJobFailure{Path: "a", Fault: outputPauseTransport, Settlement: paused},
			shareStopped: true,
			want:         FileFailure{Path: "a", Kind: FileFailureShareStopped},
		},
		{
			name:         "stopped share attributes pre-transaction transport interruption",
			item:         transfer.FileJobFailure{Path: "a", Stage: transfer.FailureFileOutput, Fault: terminalTransport},
			shareStopped: true,
			want:         FileFailure{Path: "a", Kind: FileFailureShareStopped},
		},
		{
			name:         "stopped share attributes pre-transaction output-pause transport exhaustion",
			item:         transfer.FileJobFailure{Path: "a", Stage: transfer.FailureFileOutput, Fault: outputPauseTransport},
			shareStopped: true,
			want:         FileFailure{Path: "a", Kind: FileFailureShareStopped},
		},
		{
			name:         "stopped share does not relabel unsettled pause failure",
			item:         transfer.FileJobFailure{Path: "a", Fault: terminalTransport, SettlementFailure: context.DeadlineExceeded},
			shareStopped: true,
			want:         FileFailure{Path: "a", Kind: FileFailureTransfer},
		},
		{
			name:         "stopped share does not attribute file-local session transport",
			item:         transfer.FileJobFailure{Path: "a", Fault: fileLocalTransport, Settlement: paused},
			shareStopped: true,
			want:         FileFailure{Path: "a", Kind: FileFailureTransfer},
		},
		{
			name:         "stopped share does not attribute session protocol fault",
			item:         transfer.FileJobFailure{Path: "a", Fault: sessionProtocol, Settlement: paused},
			shareStopped: true,
			want:         FileFailure{Path: "a", Kind: FileFailureTransfer},
		},
		{
			name:         "stopped share does not relabel definite file failure",
			item:         transfer.FileJobFailure{Path: "a", Fault: terminalTransport, Settlement: failed},
			shareStopped: true,
			want:         FileFailure{Path: "a", Kind: FileFailureTransfer},
		},
		{
			name:         "stopped share does not mask local output fault",
			item:         transfer.FileJobFailure{Path: "a", Fault: outputIO, Settlement: paused},
			shareStopped: true,
			want:         FileFailure{Path: "a", Kind: FileFailureOutput},
		},
		{
			name:         "stopped share does not mask source unavailable fault",
			item:         transfer.FileJobFailure{Path: "a", Fault: sourceUnavailable, Settlement: paused},
			shareStopped: true,
			want:         FileFailure{Path: "a", Kind: FileFailureSourceUnavailable},
		},
		{
			name:         "wait timeout attributes session-terminal transport pause",
			item:         transfer.FileJobFailure{Path: "a", Fault: terminalTransport, Settlement: paused},
			waitTimedOut: true,
			want:         FileFailure{Path: "a", Kind: FileFailureTimedOut},
		},
		{
			name:         "wait timeout attributes pre-transaction session-terminal transport interruption",
			item:         transfer.FileJobFailure{Path: "a", Stage: transfer.FailureFileOutput, Fault: terminalTransport},
			waitTimedOut: true,
			want:         FileFailure{Path: "a", Kind: FileFailureTimedOut},
		},
		{
			name:         "wait timeout does not relabel unsettled pause failure",
			item:         transfer.FileJobFailure{Path: "a", Fault: terminalTransport, SettlementFailure: context.DeadlineExceeded},
			waitTimedOut: true,
			want:         FileFailure{Path: "a", Kind: FileFailureTransfer},
		},
		{
			name:         "wait timeout does not attribute output-pause transport",
			item:         transfer.FileJobFailure{Path: "a", Fault: outputPauseTransport, Settlement: paused},
			waitTimedOut: true,
			want:         FileFailure{Path: "a", Kind: FileFailureTransfer},
		},
		{
			name:         "wait timeout does not relabel definite file failure",
			item:         transfer.FileJobFailure{Path: "a", Fault: terminalTransport, Settlement: failed},
			waitTimedOut: true,
			want:         FileFailure{Path: "a", Kind: FileFailureTransfer},
		},
		{
			name:         "wait timeout does not mask local output fault",
			item:         transfer.FileJobFailure{Path: "a", Fault: outputIO, Settlement: paused},
			waitTimedOut: true,
			want:         FileFailure{Path: "a", Kind: FileFailureOutput},
		},
		{
			name: "unconfirmed transport loss classifies as transfer",
			item: transfer.FileJobFailure{Path: "a", Fault: terminalTransport, Settlement: paused},
			want: FileFailure{Path: "a", Kind: FileFailureTransfer},
		},
		{
			name: "output contract breach classifies as output",
			item: transfer.FileJobFailure{Path: "a", Stage: transfer.FailureFileOutput, Fault: outputContract, Settlement: paused},
			want: FileFailure{Path: "a", Kind: FileFailureOutput},
		},
		{
			name: "checkpoint fault classifies as output",
			item: transfer.FileJobFailure{Path: "a", Fault: checkpointIO, Settlement: paused},
			want: FileFailure{Path: "a", Kind: FileFailureOutput},
		},
		{
			name: "session dependency contract classifies as transfer",
			item: transfer.FileJobFailure{Path: "a", Stage: transfer.FailureBlockTransfer, Fault: dependencyContract, Settlement: paused},
			want: FileFailure{Path: "a", Kind: FileFailureTransfer},
		},
		{
			name: "permanent source fault classifies as source unavailable",
			item: transfer.FileJobFailure{Path: "a", Fault: sourcePermanent, Settlement: failed},
			want: FileFailure{Path: "a", Kind: FileFailureSourceUnavailable},
		},
		{
			name: "catalog unavailable fault classifies as transfer",
			item: transfer.FileJobFailure{Path: "a", Fault: catalogUnavailable, Settlement: paused},
			want: FileFailure{Path: "a", Kind: FileFailureTransfer},
		},
		{
			name: "concrete fault outranks caller cancellation",
			item: transfer.FileJobFailure{Path: "a", Fault: outputIO, Settlement: paused, Interruption: transfer.TransferInterruptionCanceled},
			want: FileFailure{Path: "a", Kind: FileFailureOutput},
		},
		{
			name: "failed settlement without fault outranks interruption as unknown",
			item: transfer.FileJobFailure{Path: "a", Settlement: failed, Interruption: transfer.TransferInterruptionCanceled},
			want: FileFailure{Path: "a", Kind: FileFailureUnknown},
		},
		{
			name: "caller cancellation without fault classifies as interrupted",
			item: transfer.FileJobFailure{Path: "a", Settlement: paused, Interruption: transfer.TransferInterruptionCanceled},
			want: FileFailure{Path: "a", Kind: FileFailureInterrupted},
		},
		{
			name: "caller deadline without fault classifies as timed out",
			item: transfer.FileJobFailure{Path: "a", Settlement: paused, Interruption: transfer.TransferInterruptionDeadline},
			want: FileFailure{Path: "a", Kind: FileFailureTimedOut},
		},
		{
			name: "zero failure falls back to unknown",
			item: transfer.FileJobFailure{Path: "a"},
			want: FileFailure{Path: "a", Kind: FileFailureUnknown},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := classifyFileFailure(test.item, test.shareStopped, test.waitTimedOut)
			if !got.Valid() {
				t.Fatalf("classifyFileFailure returned invalid value: %+v", got)
			}
			if got != test.want {
				t.Fatalf("classifyFileFailure(%+v, stop=%t, timeout=%t) = %+v, want %+v", test.item, test.shareStopped, test.waitTimedOut, got, test.want)
			}
		})
	}
}

func TestClassifyDirectoryFailure(t *testing.T) {
	mustFault := mustItemFailureFault(t)
	staleDir := mustFault(transferfault.NewCatalog(transferfault.ScopeDirectoryLocal, transferfault.CatalogDirectoryStale))
	catalogUnavailable := mustFault(transferfault.NewCatalog(transferfault.ScopeDirectoryLocal, transferfault.CatalogUnavailable))
	outputBinding := mustFault(transferfault.NewOutput(transferfault.ScopeDirectoryLocal, transferfault.OutputDirectoryBinding))
	checkpointIO := mustFault(transferfault.NewCheckpoint(transferfault.ScopeOutputPause, transferfault.CheckpointStateIO))

	tests := []struct {
		name string
		item transfer.DirectoryJobFailure
		want DirectoryFailure
	}{
		{
			name: "stale directory counts as source changed",
			item: transfer.DirectoryJobFailure{Path: "docs", Fault: staleDir},
			want: DirectoryFailure{Path: "docs", Kind: DirectoryFailureSourceChanged},
		},
		{
			name: "output binding failure counts as output",
			item: transfer.DirectoryJobFailure{Path: "docs", Stage: transfer.FailureDirectoryOutput, Fault: outputBinding},
			want: DirectoryFailure{Path: "docs", Kind: DirectoryFailureOutput},
		},
		{
			name: "checkpoint failure counts as output",
			item: transfer.DirectoryJobFailure{Path: "docs", Stage: transfer.FailureDirectoryOutput, Fault: checkpointIO},
			want: DirectoryFailure{Path: "docs", Kind: DirectoryFailureOutput},
		},
		{
			name: "catalog unavailable counts as unavailable",
			item: transfer.DirectoryJobFailure{Path: "docs", Stage: transfer.FailureDirectoryDiscovery, Fault: catalogUnavailable},
			want: DirectoryFailure{Path: "docs", Kind: DirectoryFailureUnavailable},
		},
		{
			name: "zero fault falls back to unavailable",
			item: transfer.DirectoryJobFailure{Path: "docs"},
			want: DirectoryFailure{Path: "docs", Kind: DirectoryFailureUnavailable},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := classifyDirectoryFailure(test.item)
			if !got.Valid() || got != test.want {
				t.Fatalf("classifyDirectoryFailure(%+v) = %+v, want %+v", test.item, got, test.want)
			}
		})
	}
}

func TestItemFailureValidityInvariants(t *testing.T) {
	if (FileFailure{}).Valid() {
		t.Fatal("zero FileFailure must be invalid")
	}
	if (FileFailure{Kind: FileFailureItemBlocked}).Valid() {
		t.Fatal("item-blocked FileFailure without ItemBlock reason must be invalid")
	}
	if (FileFailure{Kind: FileFailureShareStopped, ItemBlock: transfer.ItemBlockOwnershipUnknown}).Valid() {
		t.Fatal("non-item-blocked FileFailure carrying ItemBlock must be invalid")
	}
	if !(FileFailure{Kind: FileFailureItemBlocked, ItemBlock: transfer.ItemBlockOwnershipUnknown}).Valid() {
		t.Fatal("item-blocked FileFailure with valid ItemBlock must be valid")
	}
	if (DirectoryFailure{}).Valid() {
		t.Fatal("zero DirectoryFailure must be invalid")
	}
	if !(DirectoryFailure{Kind: DirectoryFailureOutput}).Valid() {
		t.Fatal("DirectoryFailure with valid kind must be valid")
	}
	if classifyFileFault(transferfault.Fault{}) != FileFailureUnknown {
		t.Fatal("invalid fault must fail closed to unknown")
	}
}

func TestSettleProjectsItemFailuresWithAuthoritativeTaskVerdicts(t *testing.T) {
	paused, _, _, _, _ := testItemFailureSettlementFixtures(t)
	mustFault := mustItemFailureFault(t)
	terminalTransport := mustFault(transferfault.NewSession(transferfault.ScopeSessionTerminal, transferfault.SessionTransport))
	outputPauseTransport := mustFault(transferfault.NewSession(transferfault.ScopeOutputPause, transferfault.SessionTransport))
	driftFault := mustFault(transferfault.NewSource(transferfault.ScopeFileLocal, transferfault.SourceRevisionChanged))
	outputIO := mustFault(transferfault.NewOutput(transferfault.ScopeFileLocal, transferfault.OutputStateIO))
	dirOutput := mustFault(transferfault.NewOutput(transferfault.ScopeDirectoryLocal, transferfault.OutputDirectoryMetadata))
	peerStopErr := testItemFailurePeerStoppedError(t)

	t.Run("cleanup deadline does not misclassify transport pause as timed out", func(t *testing.T) {
		settled, err := Settle(SettlementInput{
			Result: transfer.JobResult{
				Outcome:          transfer.DirectTreeOutcomePaused,
				TerminationFault: terminalTransport,
				Files: []transfer.FileJobFailure{{
					Path: "dir/file.bin", Stage: transfer.FailureBlockTransfer, Fault: terminalTransport, Settlement: paused,
				}},
			},
			ReplacementError:   &relayv2.RelayError{Code: v2.ErrorAccessDenied},
			OutputCleanupError: context.DeadlineExceeded,
		})
		if err != nil {
			t.Fatal(err)
		}
		if len(settled.Value.ItemFailures.Files) != 1 || settled.Value.ItemFailures.Files[0].Kind != FileFailureTransfer {
			t.Fatalf("ItemFailures = %+v, want transfer failure unaffected by cleanup deadline", settled.Value.ItemFailures)
		}
	})

	t.Run("mixed source drift and wait timeout attributes each file independently", func(t *testing.T) {
		settled, err := Settle(SettlementInput{
			Result: transfer.JobResult{
				Outcome:          transfer.DirectTreeOutcomePaused,
				SourceDriftFault: driftFault,
				TerminationFault: terminalTransport,
				Files: []transfer.FileJobFailure{
					{Path: "drifted.bin", Stage: transfer.FailureRevisionOpen, Fault: driftFault, Settlement: paused},
					{Path: "inflight.bin", Stage: transfer.FailureBlockTransfer, Fault: terminalTransport, Settlement: paused},
				},
			},
			ReplacementError: errors.Join(relayset.ErrReceiverWaitExpired, &relayv2.RelayError{Code: v2.ErrorNotFound}),
		})
		if err != nil {
			t.Fatal(err)
		}
		got := settled.Value.ItemFailures.Files
		if len(got) != 2 || got[0].Kind != FileFailureSourceChanged || got[1].Kind != FileFailureTimedOut {
			t.Fatalf("ItemFailures.Files = %+v, want [source_changed, timed_out]", got)
		}
	})

	t.Run("stopped share keeps local output fault beside stopped files and directories", func(t *testing.T) {
		settled, err := Settle(SettlementInput{
			Result: transfer.JobResult{
				Outcome:                  transfer.DirectTreeOutcomePaused,
				TerminationFault:         outputPauseTransport,
				TerminationCause:         relayset.ErrReceiverShareStopped,
				OmittedFileFailures:      math.MaxUint64,
				OmittedDirectoryFailures: 2,
				Files: []transfer.FileJobFailure{
					{Path: "a.bin", Stage: transfer.FailureBlockTransfer, Fault: outputPauseTransport, Settlement: paused},
					{Path: "b.bin", Stage: transfer.FailureFileOutput, Fault: outputIO, Settlement: paused},
				},
				Directories: []transfer.DirectoryJobFailure{
					{Path: "sub", Stage: transfer.FailureDirectoryOutput, Fault: dirOutput},
				},
			},
			RuntimeError: peerStopErr,
		})
		if err != nil {
			t.Fatal(err)
		}
		items := settled.Value.ItemFailures
		if len(items.Files) != 2 || items.Files[0].Kind != FileFailureShareStopped || items.Files[1].Kind != FileFailureOutput {
			t.Fatalf("ItemFailures.Files = %+v, want [share_stopped, output]", items.Files)
		}
		if len(items.Directories) != 1 || items.Directories[0].Kind != DirectoryFailureOutput {
			t.Fatalf("ItemFailures.Directories = %+v, want [output]", items.Directories)
		}
		if items.Omitted != math.MaxUint64 {
			t.Fatalf("ItemFailures.Omitted = %d, want saturated MaxUint64", items.Omitted)
		}
	})
}

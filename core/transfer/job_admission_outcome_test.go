package transfer

import (
	"context"
	"errors"
	"math"
	"slices"
	"testing"

	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/content"
	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/transfer/fault"
)

type scriptedAdmissionOutput struct {
	*jobOutput
	lookupErr map[catalog.FileID]error
	beginErr  map[catalog.FileID]error
}

func (o *scriptedAdmissionOutput) OpenDirectTree(
	ctx context.Context, intent ReceiveIntent,
) (DirectTreeSession, error) {
	session, err := o.jobOutput.OpenDirectTree(ctx, intent)
	if err != nil || session == nil {
		return session, err
	}
	return o, nil
}

func (o *scriptedAdmissionOutput) LookupDelivery(
	_ context.Context, fileID catalog.FileID, _ string,
) (HistoricalDelivery, bool, error) {
	if err := o.lookupErr[fileID]; err != nil {
		return HistoricalDelivery{}, false, err
	}
	return HistoricalDelivery{}, false, nil
}

func (o *scriptedAdmissionOutput) BeginFile(ctx context.Context, file MaterializationFile) (FileStart, error) {
	if err := o.beginErr[file.Descriptor().FileID()]; err != nil {
		return FileStart{}, err
	}
	return o.jobOutput.BeginFile(ctx, file)
}

func TestTransferJobUnadmittedFileOutcomesAndTraceOrder(t *testing.T) {
	const chunk = uint64(catalog.MinChunkSize)
	fileLocalIO := outputFailure(fault.ScopeFileLocal, fault.OutputStateIO, errors.New("isolated create failed"))
	fileLocalNamespace := outputFailure(fault.ScopeFileLocal, fault.OutputNamespaceUnsafe, errors.New("unsafe name"))
	outputPauseIO := outputFailure(fault.ScopeOutputPause, fault.OutputStateIO, errors.New("journal lost"))

	tests := []struct {
		name                string
		openErr             error
		openSizeMismatch    bool
		beginErr            error
		lookupErr           error
		noIsolation         bool
		wantOutcome         DirectTreeOutcome
		wantDownloaded      uint64
		wantFailed          uint64
		wantListed          int
		expectAdmittedTrace bool
		expectCleanupAfter  bool
	}{
		{
			name:           "open revision changed counts as failed without file_admitted trace",
			openErr:        sourceChangedFailure(errors.New("stale")),
			wantOutcome:    DirectTreeOutcomePartial,
			wantDownloaded: 1, wantFailed: 1, wantListed: 1,
		},
		{
			name:             "open revision identity mismatch counts as failed before cleanup trace",
			openSizeMismatch: true,
			wantOutcome:      DirectTreeOutcomePartial,
			wantDownloaded:   1, wantFailed: 1, wantListed: 1,
			expectCleanupAfter: true,
		},
		{
			name:           "open revision invalidated counts as failed without file_admitted trace",
			openErr:        sourceInvalidatedFailure(ErrBlockInvalidated),
			wantOutcome:    DirectTreeOutcomePartial,
			wantDownloaded: 1, wantFailed: 1, wantListed: 1,
		},
		{
			name:           "open permanent source error counts as failed without file_admitted trace",
			openErr:        sourcePermanentFailure(errors.New("unreadable")),
			wantOutcome:    DirectTreeOutcomePartial,
			wantDownloaded: 1, wantFailed: 1, wantListed: 1,
		},
		{
			name:           "open transient source unavailable counts as failed without file_admitted trace",
			openErr:        sourceUnavailableFailure(errors.New("busy")),
			wantOutcome:    DirectTreeOutcomePartial,
			wantDownloaded: 1, wantFailed: 1, wantListed: 1,
		},
		{
			name:           "begin isolated output error counts as failed before cleanup trace",
			beginErr:       fileLocalIO,
			wantOutcome:    DirectTreeOutcomePartial,
			wantDownloaded: 1, wantFailed: 1, wantListed: 1,
			expectAdmittedTrace: true,
			expectCleanupAfter:  true,
		},
		{
			name:           "begin unsafe namespace error counts as failed before cleanup trace",
			beginErr:       fileLocalNamespace,
			wantOutcome:    DirectTreeOutcomePartial,
			wantDownloaded: 1, wantFailed: 1, wantListed: 1,
			expectAdmittedTrace: true,
			expectCleanupAfter:  true,
		},
		{
			name:           "begin source unavailable counts as failed before cleanup trace",
			beginErr:       sourceUnavailableFailure(errors.New("comparison unavailable")),
			wantOutcome:    DirectTreeOutcomePartial,
			wantDownloaded: 1, wantFailed: 1, wantListed: 1,
			expectAdmittedTrace: true,
			expectCleanupAfter:  true,
		},
		{
			name:                "lookup delivery isolated output error counts as failed",
			lookupErr:           fileLocalIO,
			wantOutcome:         DirectTreeOutcomePartial,
			wantDownloaded:      1,
			wantFailed:          1,
			wantListed:          1,
			expectAdmittedTrace: true,
		},
		{
			name:        "open terminal session fault stops job uncounted without file_admitted trace",
			openErr:     sessionTransportFailure(errors.New("disconnected")),
			wantOutcome: DirectTreeOutcomePaused,
		},
		{
			name:                "begin job-pausing output fault stops job uncounted before cleanup trace",
			beginErr:            outputPauseIO,
			wantOutcome:         DirectTreeOutcomePaused,
			wantListed:          1,
			expectAdmittedTrace: true,
			expectCleanupAfter:  true,
		},
		{
			name:                "begin file-local output fault without isolation pauses job uncounted",
			beginErr:            fileLocalIO,
			noIsolation:         true,
			wantOutcome:         DirectTreeOutcomePaused,
			wantListed:          1,
			expectAdmittedTrace: true,
			expectCleanupAfter:  true,
		},
	}

	for index, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			seed := byte(0xb0 + index*4)
			share := transferID[catalog.ShareInstance](seed)
			root := transferID[catalog.DirectoryID](seed + 1)
			target := transferID[catalog.FileID](seed + 2)
			good := transferID[catalog.FileID](seed + 3)
			goodOpen, err := NewOpenedRevision(transferID[RevisionHandle](seed+1), jobDescriptor(t, share, good, seed+2, chunk))
			if err != nil {
				t.Fatal(err)
			}
			revisions := &jobRevisionClient{
				opened:   map[catalog.FileID]OpenedRevision{good: goodOpen},
				failures: make(map[catalog.FileID]error),
			}
			if test.openErr != nil {
				revisions.failures[target] = test.openErr
			} else {
				openedSize := chunk
				if test.openSizeMismatch {
					openedSize = 2 * chunk
				}
				targetOpen, openErr := NewOpenedRevision(transferID[RevisionHandle](seed+3), jobDescriptor(t, share, target, seed+4, openedSize))
				if openErr != nil {
					t.Fatal(openErr)
				}
				revisions.opened[target] = targetOpen
			}
			baseOutput := newJobOutput(share)
			if test.noIsolation {
				caps := baseOutput.Capabilities()
				caps.FileFailureIsolation = false
				baseOutput.capabilitiesOverride = &caps
			}
			var materializer DirectTreeMaterializer = baseOutput
			if test.beginErr != nil || test.lookupErr != nil {
				materializer = &scriptedAdmissionOutput{
					jobOutput: baseOutput,
					lookupErr: map[catalog.FileID]error{target: test.lookupErr},
					beginErr:  map[catalog.FileID]error{target: test.beginErr},
				}
			}
			stream := newTestDiagnosticsStream(t)
			rules, err := NewSelectionRules(true, nil)
			if err != nil {
				t.Fatal(err)
			}
			job, err := newTestTransferJob(t, testTransferJobConfig{
				ShareInstance: share, SyntheticRoot: root, Rules: rules,
				Catalog: failingCatalog{
					snapshots: map[catalog.DirectoryID]catalog.DirectorySnapshot{
						root: jobSnapshot(t, share, root, seed,
							jobEntry(t, target, "a-target.bin", chunk),
							jobEntry(t, good, "b-good.bin", chunk),
						),
					},
					failures: make(map[catalog.DirectoryID]error),
				},
				Revisions: revisions, Blocks: scriptedRangeReader{}, Materializer: materializer,
				Diagnostics: stream.Sink(),
			})
			if err != nil {
				t.Fatal(err)
			}
			result := job.Run(context.Background())
			outcomes := result.Progress.FileOutcomes
			if result.Outcome != test.wantOutcome || !result.Progress.CountersExact ||
				outcomes.DownloadedFiles != test.wantDownloaded ||
				outcomes.FailedFiles != test.wantFailed ||
				outcomes.PausedFiles != 0 ||
				len(result.Files) != test.wantListed {
				t.Fatalf("result outcome=%v listed=%d outcomes=%+v exact=%t; want outcome=%v listed=%d downloaded=%d failed=%d paused=0",
					result.Outcome, len(result.Files), outcomes, result.Progress.CountersExact,
					test.wantOutcome, test.wantListed, test.wantDownloaded, test.wantFailed)
			}

			targetID := diagnostics.Identity(target.Bytes()).Text()
			admittedIdx, cleanupIdx := -1, -1
			var admittedFailed, admittedPaused, cleanupFailed, cleanupPaused uint64
			for i, rec := range drainTestDiagnostics(stream) {
				payload := rec.Payload()
				if payload.Get("file_id").Text() != targetID {
					continue
				}
				switch payload.Get("stage").Text() {
				case TransferFileAdmitted.DiagnosticName():
					admittedIdx = i
					tracedOutcomes := payload.Get("progress").Get("file_outcomes")
					admittedFailed = tracedOutcomes.Get("failed_files").Uint()
					admittedPaused = tracedOutcomes.Get("paused_files").Uint()
				case TransferRevisionCleanupSettled.DiagnosticName():
					cleanupIdx = i
					tracedOutcomes := payload.Get("progress").Get("file_outcomes")
					cleanupFailed = tracedOutcomes.Get("failed_files").Uint()
					cleanupPaused = tracedOutcomes.Get("paused_files").Uint()
				}
			}
			if (admittedIdx >= 0) != test.expectAdmittedTrace {
				t.Fatalf("file_admitted trace index=%d, expectAdmittedTrace=%t", admittedIdx, test.expectAdmittedTrace)
			}
			if test.expectAdmittedTrace && (admittedFailed != test.wantFailed || admittedPaused != 0) {
				t.Fatalf("file_admitted trace had stale counters: failed=%d paused=%d, want failed=%d paused=0",
					admittedFailed, admittedPaused, test.wantFailed)
			}
			if test.expectCleanupAfter {
				if cleanupIdx < 0 || admittedIdx >= cleanupIdx {
					t.Fatalf("trace order mismatch: file_admitted=%d revision_cleanup_settled=%d", admittedIdx, cleanupIdx)
				}
				if cleanupFailed != test.wantFailed || cleanupPaused != 0 {
					t.Fatalf("revision_cleanup_settled trace had stale counters: failed=%d paused=%d, want failed=%d paused=0",
						cleanupFailed, cleanupPaused, test.wantFailed)
				}
			}
		})
	}
}

func TestTransferJobSettledFailureTracesOrderBeforeRevisionCleanup(t *testing.T) {
	const chunk = uint64(catalog.MinChunkSize)
	for _, tc := range []struct {
		name       string
		readErr    error
		wantFailed uint64
		wantPaused uint64
	}{
		{
			name:       "retired mid-transfer failure settles before revision cleanup",
			readErr:    sourceInvalidatedFailure(ErrBlockInvalidated),
			wantFailed: 1,
		},
		{
			name:       "paused mid-transfer failure settles before revision cleanup",
			readErr:    sourceUnavailableFailure(errors.New("temporary read error")),
			wantPaused: 1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			share := transferID[catalog.ShareInstance](0xe1)
			root := transferID[catalog.DirectoryID](0xe2)
			target := transferID[catalog.FileID](0xe3)
			opened, err := NewOpenedRevision(transferID[RevisionHandle](0xe4), jobDescriptor(t, share, target, 0xe5, chunk))
			if err != nil {
				t.Fatal(err)
			}
			stream := newTestDiagnosticsStream(t)
			rules, err := NewSelectionRules(true, nil)
			if err != nil {
				t.Fatal(err)
			}
			job, err := newTestTransferJob(t, testTransferJobConfig{
				ShareInstance: share, SyntheticRoot: root, Rules: rules,
				Catalog: failingCatalog{
					snapshots: map[catalog.DirectoryID]catalog.DirectorySnapshot{
						root: jobSnapshot(t, share, root, 0xe6, jobEntry(t, target, "target.bin", chunk)),
					},
					failures: make(map[catalog.DirectoryID]error),
				},
				Revisions: &jobRevisionClient{
					opened:   map[catalog.FileID]OpenedRevision{target: opened},
					failures: make(map[catalog.FileID]error),
				},
				Blocks: rangeReaderFunc(func(context.Context, RevisionHandle, content.FileRevisionDescriptor, content.Range, RangeSink) error {
					return tc.readErr
				}),
				Materializer: newJobOutput(share),
				Diagnostics:  stream.Sink(),
			})
			if err != nil {
				t.Fatal(err)
			}
			result := job.Run(context.Background())
			if result.Outcome != DirectTreeOutcomePartial ||
				result.Progress.FileOutcomes.FailedFiles != tc.wantFailed ||
				result.Progress.FileOutcomes.PausedFiles != tc.wantPaused {
				t.Fatalf("result=%+v, want failed=%d paused=%d", result, tc.wantFailed, tc.wantPaused)
			}
			settledIdx, cleanupIdx := -1, -1
			var settledFailed, settledPaused, cleanupFailed, cleanupPaused uint64
			for i, rec := range drainTestDiagnostics(stream) {
				payload := rec.Payload()
				tracedOutcomes := payload.Get("progress").Get("file_outcomes")
				switch payload.Get("stage").Text() {
				case TransferFileSettled.DiagnosticName():
					settledIdx = i
					settledFailed = tracedOutcomes.Get("failed_files").Uint()
					settledPaused = tracedOutcomes.Get("paused_files").Uint()
				case TransferRevisionCleanupSettled.DiagnosticName():
					cleanupIdx = i
					cleanupFailed = tracedOutcomes.Get("failed_files").Uint()
					cleanupPaused = tracedOutcomes.Get("paused_files").Uint()
				}
			}
			if settledIdx < 0 || cleanupIdx <= settledIdx ||
				settledFailed != tc.wantFailed || settledPaused != tc.wantPaused ||
				cleanupFailed != tc.wantFailed || cleanupPaused != tc.wantPaused {
				t.Fatalf("settledIdx=%d (%d,%d) cleanupIdx=%d (%d,%d), want (%d,%d)",
					settledIdx, settledFailed, settledPaused, cleanupIdx, cleanupFailed, cleanupPaused,
					tc.wantFailed, tc.wantPaused)
			}
		})
	}
}

type failingSecondOpenRevisions struct {
	*sequencedRevisionClient
	failSecond error
	calls      int
}

func (c *failingSecondOpenRevisions) OpenRevision(ctx context.Context, file catalog.FileID) (OpenedRevision, error) {
	c.calls++
	if c.calls == 2 && c.failSecond != nil {
		return OpenedRevision{}, c.failSecond
	}
	return c.sequencedRevisionClient.OpenRevision(ctx, file)
}

func TestTransferJobReadmissionFailureTracePreservesAdmissionBoundary(t *testing.T) {
	window := uint64(defaultFileReadWindowBlocks) * uint64(catalog.MinChunkSize)
	size := 2 * window

	for _, tc := range []struct {
		name               string
		failOpenOnSecond   bool
		mismatchSizeSecond bool
		mismatchMetaSecond bool
		failBeginOnSecond  bool
		wantFailedAdmitted int
		expectCleanupAfter bool
	}{
		{
			name:               "reopen open failure does not emit bogus file_admitted",
			failOpenOnSecond:   true,
			wantFailedAdmitted: 0,
		},
		{
			name:               "reopen revision identity mismatch settles paused before cleanup",
			mismatchSizeSecond: true,
			wantFailedAdmitted: 0,
			expectCleanupAfter: true,
		},
		{
			name:               "reopen comparison mismatch settles paused before cleanup",
			mismatchMetaSecond: true,
			wantFailedAdmitted: 0,
			expectCleanupAfter: true,
		},
		{
			name:               "reopen begin failure emits failed file_admitted before cleanup",
			failBeginOnSecond:  true,
			wantFailedAdmitted: 1,
			expectCleanupAfter: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			share := transferID[catalog.ShareInstance](0xf1)
			root := transferID[catalog.DirectoryID](0xf2)
			file := transferID[catalog.FileID](0xf3)
			descriptors := metadataRevisionDescriptors(t, share, file, size, 31, 32)
			openSequence := slices.Clone(descriptors)
			if tc.mismatchSizeSecond {
				openSequence[1] = jobDescriptor(t, share, file, 33, size+window)
			}
			if tc.mismatchMetaSecond {
				otherMeta, metaErr := content.SourceMetadataFromBytes(slices.Repeat([]byte{0x8b}, 32))
				if metaErr != nil {
					t.Fatal(metaErr)
				}
				openSequence[1] = content.BindRevisionMetadata(jobDescriptor(t, share, file, 34, size), otherMeta)
			}
			baseRevisions := newSequencedRevisionClient(map[catalog.FileID][]content.FileRevisionDescriptor{
				file: openSequence,
			})
			var revisions RevisionClient = baseRevisions
			if tc.failOpenOnSecond {
				revisions = &failingSecondOpenRevisions{
					sequencedRevisionClient: baseRevisions,
					failSecond:              sourceChangedFailure(errors.New("changed on reopen")),
				}
			}
			output := newJobOutput(share)
			if tc.failBeginOnSecond {
				calls := 0
				output.beginHook = func(MaterializationFile) {
					calls++
					if calls == 2 {
						output.beginErr = outputFailure(fault.ScopeFileLocal, fault.OutputStateIO, errors.New("reopen begin failed"))
					}
				}
			}
			stream := newTestDiagnosticsStream(t)
			rules, err := NewSelectionRules(true, nil)
			if err != nil {
				t.Fatal(err)
			}
			blocks := &scriptedReopenBlocks{
				revisions: descriptors,
				client:    baseRevisions,
				reopenOnOffset: func(revision content.FileRevision, offset uint64) (int, bool) {
					return 1, revision == descriptors[0].FileRevision() && offset >= window
				},
			}
			job, err := newTestTransferJob(t, testTransferJobConfig{
				ShareInstance: share, SyntheticRoot: root, Rules: rules,
				Catalog: failingCatalog{
					snapshots: map[catalog.DirectoryID]catalog.DirectorySnapshot{
						root: jobSnapshot(t, share, root, 1, jobEntry(t, file, "reopen.bin", size)),
					},
					failures: make(map[catalog.DirectoryID]error),
				},
				Revisions: revisions, Blocks: blocks, Materializer: output, Diagnostics: stream.Sink(),
			})
			if err != nil {
				t.Fatal(err)
			}
			result := job.Run(context.Background())
			baseRevisions.assertAllReleased(t)
			if result.Outcome != DirectTreeOutcomePartial || len(result.Files) != 1 ||
				result.Files[0].Settlement.Kind() != FilePaused ||
				result.Progress.FileOutcomes != (FileOutcomeSummary{PausedFiles: 1}) {
				t.Fatalf("result=%+v, want paused settlement", result)
			}
			failedAdmitted := 0
			admissionFailedIdx, settledIdx, lastCleanupIdx := -1, -1, -1
			var settledPaused, cleanupPaused uint64
			for i, rec := range drainTestDiagnostics(stream) {
				payload := rec.Payload()
				tracedOutcomes := payload.Get("progress").Get("file_outcomes")
				switch payload.Get("stage").Text() {
				case TransferFileAdmitted.DiagnosticName():
					if payload.Get("failed").Bool() {
						failedAdmitted++
						if tracedOutcomes.Get("paused_files").Uint() != 1 {
							t.Fatalf("failed file_admitted had stale paused_files=%d", tracedOutcomes.Get("paused_files").Uint())
						}
					}
				case TransferFileRevisionReadmission.DiagnosticName():
					if payload.Get("revision_readmission").Get("decision").Text() == "admission-failed" {
						admissionFailedIdx = i
						if tracedOutcomes.Get("paused_files").Uint() != 1 {
							t.Fatalf("admission-failed trace had stale paused_files=%d", tracedOutcomes.Get("paused_files").Uint())
						}
					}
				case TransferFileSettled.DiagnosticName():
					settledIdx = i
					settledPaused = tracedOutcomes.Get("paused_files").Uint()
				case TransferRevisionCleanupSettled.DiagnosticName():
					lastCleanupIdx = i
					cleanupPaused = tracedOutcomes.Get("paused_files").Uint()
				}
			}
			if failedAdmitted != tc.wantFailedAdmitted || admissionFailedIdx < 0 ||
				settledIdx <= admissionFailedIdx || settledPaused != 1 {
				t.Fatalf("failedAdmitted=%d (want %d) admissionFailedIdx=%d settledIdx=%d settledPaused=%d",
					failedAdmitted, tc.wantFailedAdmitted, admissionFailedIdx, settledIdx, settledPaused)
			}
			if tc.expectCleanupAfter && (lastCleanupIdx <= settledIdx || cleanupPaused != 1) {
				t.Fatalf("reopen cleanup order mismatch: settledIdx=%d lastCleanupIdx=%d cleanupPaused=%d",
					settledIdx, lastCleanupIdx, cleanupPaused)
			}
		})
	}
}

func TestTransferJobSettlementFailureOrdersSettledBeforeRevisionCleanup(t *testing.T) {
	for _, tc := range []struct {
		name      string
		configure func(*jobOutput)
	}{
		{
			name: "commit error traces file_settled before revision cleanup",
			configure: func(output *jobOutput) {
				output.transactionScript.commitErr = outputFailure(fault.ScopeOutputPause, fault.OutputStateIO, errors.New("commit failed"))
			},
		},
		{
			name: "invalid commit settlement traces file_settled before revision cleanup",
			configure: func(output *jobOutput) {
				invalid := FileSettlement{}
				output.transactionScript.commitResult = &invalid
			},
		},
		{
			name: "invalid immediate start traces file_settled before revision cleanup",
			configure: func(output *jobOutput) {
				output.nilTransaction = true
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			share := transferID[catalog.ShareInstance](0xc1)
			output := newJobOutput(share)
			tc.configure(output)
			revisions := &jobRevisionClient{}
			stream := newTestDiagnosticsStream(t)
			job, _ := branchJob(t, output, revisions, scriptedRangeReader{})
			job.diagnostics = stream.Sink()
			result := job.Run(context.Background())
			if result.Outcome != DirectTreeOutcomePaused || result.SettlementFailure == nil || len(revisions.released) != 1 {
				t.Fatalf("result=%+v released=%v", result, revisions.released)
			}
			settledIdx, cleanupIdx := -1, -1
			var settledFailed bool
			for i, rec := range drainTestDiagnostics(stream) {
				payload := rec.Payload()
				switch payload.Get("stage").Text() {
				case TransferFileSettled.DiagnosticName():
					settledIdx = i
					settledFailed = payload.Get("failed").Bool()
				case TransferRevisionCleanupSettled.DiagnosticName():
					cleanupIdx = i
				}
			}
			if settledIdx < 0 || !settledFailed || cleanupIdx <= settledIdx {
				t.Fatalf("settledIdx=%d settledFailed=%t cleanupIdx=%d, want failed file_settled before revision_cleanup_settled",
					settledIdx, settledFailed, cleanupIdx)
			}
		})
	}
}

func TestAcceptUnadmittedFileFailureOverflowMarksInexact(t *testing.T) {
	tracker := newReceiveProgressTracker()
	tracker.snapshot.FileOutcomes.FailedFiles = math.MaxUint64
	tracker.acceptUnadmittedFileFailure()
	snap := tracker.snapshotValue()
	if snap.CountersExact || snap.FileOutcomes.FailedFiles != math.MaxUint64 {
		t.Fatalf("snapshot=%+v, want inexact saturated FailedFiles", snap)
	}
}

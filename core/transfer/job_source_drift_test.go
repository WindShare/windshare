package transfer

import (
	"context"
	"errors"
	"math"
	"testing"

	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/content"
	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/transfer/fault"
)

func TestTransferJobOnlySourceChangedFilesMatchesRuntimeOutcomes(t *testing.T) {
	const chunk = uint64(catalog.MinChunkSize)
	runScenario := func(t *testing.T, extraFailure error, reader RangeReader) JobResult {
		t.Helper()
		share := transferID[catalog.ShareInstance](0x91)
		root := transferID[catalog.DirectoryID](0x92)
		good := transferID[catalog.FileID](0x93)
		drifted := transferID[catalog.FileID](0x94)
		extra := transferID[catalog.FileID](0x95)
		entries := []catalog.Entry{
			jobEntry(t, good, "good.bin", chunk),
			jobEntry(t, drifted, "drifted.bin", chunk),
		}
		if extraFailure != nil {
			entries = append(entries, jobEntry(t, extra, "extra.bin", chunk))
		}
		goodDesc := jobDescriptor(t, share, good, 0x96, chunk)
		goodOpen, err := NewOpenedRevision(transferID[RevisionHandle](0x97), goodDesc)
		if err != nil {
			t.Fatal(err)
		}
		revisions := &jobRevisionClient{
			opened:   map[catalog.FileID]OpenedRevision{good: goodOpen},
			failures: map[catalog.FileID]error{drifted: sourceChangedFailure(errors.New("stale"))},
		}
		if extraFailure != nil {
			revisions.failures[extra] = extraFailure
		}
		if reader == nil {
			reader = scriptedRangeReader{}
		}
		rules, err := NewSelectionRules(true, nil)
		if err != nil {
			t.Fatal(err)
		}
		job, err := newTestTransferJob(t, testTransferJobConfig{
			ShareInstance: share, SyntheticRoot: root, Rules: rules,
			Catalog: failingCatalog{
				snapshots: map[catalog.DirectoryID]catalog.DirectorySnapshot{
					root: jobSnapshot(t, share, root, 0x98, entries...),
				},
				failures: make(map[catalog.DirectoryID]error),
			},
			Revisions: revisions, Blocks: reader, Materializer: newJobOutput(share),
		})
		if err != nil {
			t.Fatal(err)
		}
		return job.Run(context.Background())
	}

	pureOpenDrift := runScenario(t, nil, nil)
	if !pureOpenDrift.OnlySourceChangedFiles() {
		t.Fatalf("pure open-time source drift returned false: %+v", pureOpenDrift)
	}
	assertFileOutcomeCounts(t, "pure open-time drift", pureOpenDrift, 1, 0)

	permanentSiblingFailure := runScenario(t, sourcePermanentFailure(errors.New("unreadable")), nil)
	if permanentSiblingFailure.OnlySourceChangedFiles() {
		t.Fatalf("mixed drift with permanent sibling failure returned true: %+v", permanentSiblingFailure)
	}
	assertFileOutcomeCounts(t, "drift plus permanent open failure", permanentSiblingFailure, 2, 0)

	mixedSiblingFailure := runScenario(t, sourceUnavailableFailure(errors.New("busy")), nil)
	if mixedSiblingFailure.OnlySourceChangedFiles() {
		t.Fatalf("mixed drift with transient sibling failure returned true: %+v", mixedSiblingFailure)
	}
	assertFileOutcomeCounts(t, "drift plus retryable open failure", mixedSiblingFailure, 1, 1)

	// Mid-transfer revision invalidation retires only the changed file and still
	// satisfies OnlySourceChangedFiles when all other discovered files publish.
	share := transferID[catalog.ShareInstance](0xa1)
	root := transferID[catalog.DirectoryID](0xa2)
	good := transferID[catalog.FileID](0xa3)
	invalidated := transferID[catalog.FileID](0xa4)
	goodOpen, err := NewOpenedRevision(transferID[RevisionHandle](0xa5), jobDescriptor(t, share, good, 0xa6, chunk))
	if err != nil {
		t.Fatal(err)
	}
	invDesc := jobDescriptor(t, share, invalidated, 0xa7, chunk)
	invOpen, err := NewOpenedRevision(transferID[RevisionHandle](0xa8), invDesc)
	if err != nil {
		t.Fatal(err)
	}
	rules, err := NewSelectionRules(true, nil)
	if err != nil {
		t.Fatal(err)
	}
	invJob, err := newTestTransferJob(t, testTransferJobConfig{
		ShareInstance: share, SyntheticRoot: root, Rules: rules,
		Catalog: failingCatalog{
			snapshots: map[catalog.DirectoryID]catalog.DirectorySnapshot{
				root: jobSnapshot(t, share, root, 0xa9,
					jobEntry(t, good, "good.bin", chunk),
					jobEntry(t, invalidated, "inv.bin", chunk),
				),
			},
			failures: make(map[catalog.DirectoryID]error),
		},
		Revisions: &jobRevisionClient{
			opened:   map[catalog.FileID]OpenedRevision{good: goodOpen, invalidated: invOpen},
			failures: make(map[catalog.FileID]error),
		},
		Blocks: rangeReaderFunc(func(ctx context.Context, handle RevisionHandle, desc content.FileRevisionDescriptor, requested content.Range, sink RangeSink) error {
			if desc.FileID() == invalidated {
				return sourceInvalidatedFailure(ErrBlockInvalidated)
			}
			return (scriptedRangeReader{}).ReadRange(ctx, handle, desc, requested, sink)
		}),
		Materializer: newJobOutput(share),
	})
	if err != nil {
		t.Fatal(err)
	}
	invResult := invJob.Run(context.Background())
	if !invResult.OnlySourceChangedFiles() {
		t.Fatalf("pure mid-transfer invalidation returned false: %+v", invResult)
	}
	assertFileOutcomeCounts(t, "mid-transfer invalidation", invResult, 1, 0)
}

// assertFileOutcomeCounts checks that every listed file failure is reflected in
// FileOutcomeSummary according to retryability, whether it failed before output
// admission or after.
func assertFileOutcomeCounts(t *testing.T, name string, result JobResult, wantFailed, wantPaused uint64) {
	t.Helper()
	outcomes := result.Progress.FileOutcomes
	wantListed := wantFailed + wantPaused
	if outcomes.FailedFiles != wantFailed || outcomes.PausedFiles != wantPaused ||
		uint64(len(result.Files)) != wantListed || outcomes.DownloadedFiles != 1 {
		t.Fatalf("%s: FailedFiles=%d PausedFiles=%d listed=%d DownloadedFiles=%d, want %d failed, %d paused, %d listed, 1 downloaded",
			name, outcomes.FailedFiles, outcomes.PausedFiles, len(result.Files), outcomes.DownloadedFiles,
			wantFailed, wantPaused, wantListed)
	}
	if !result.Progress.CountersExact {
		t.Fatalf("%s: counters became inexact", name)
	}
}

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
	outputPauseIO := outputFailure(fault.ScopeOutputPause, fault.OutputStateIO, errors.New("journal lost"))

	tests := []struct {
		name               string
		openErr            error
		beginErr           error
		lookupErr          error
		noIsolation        bool
		wantOutcome        DirectTreeOutcome
		wantDownloaded     uint64
		wantFailed         uint64
		wantPaused         uint64
		wantListed         int
		expectCleanupAfter bool
	}{
		{
			name:           "open revision changed counts as failed",
			openErr:        sourceChangedFailure(errors.New("stale")),
			wantOutcome:    DirectTreeOutcomePartial,
			wantDownloaded: 1, wantFailed: 1, wantListed: 1,
		},
		{
			name:           "open revision invalidated counts as failed",
			openErr:        sourceInvalidatedFailure(ErrBlockInvalidated),
			wantOutcome:    DirectTreeOutcomePartial,
			wantDownloaded: 1, wantFailed: 1, wantListed: 1,
		},
		{
			name:           "open permanent source error counts as failed",
			openErr:        sourcePermanentFailure(errors.New("unreadable")),
			wantOutcome:    DirectTreeOutcomePartial,
			wantDownloaded: 1, wantFailed: 1, wantListed: 1,
		},
		{
			name:           "open transient source unavailable counts as paused",
			openErr:        sourceUnavailableFailure(errors.New("busy")),
			wantOutcome:    DirectTreeOutcomePartial,
			wantDownloaded: 1, wantPaused: 1, wantListed: 1,
		},
		{
			name:           "begin isolated output error counts as paused before cleanup trace",
			beginErr:       fileLocalIO,
			wantOutcome:    DirectTreeOutcomePartial,
			wantDownloaded: 1, wantPaused: 1, wantListed: 1,
			expectCleanupAfter: true,
		},
		{
			name:           "begin source unavailable counts as paused before cleanup trace",
			beginErr:       sourceUnavailableFailure(errors.New("comparison unavailable")),
			wantOutcome:    DirectTreeOutcomePartial,
			wantDownloaded: 1, wantPaused: 1, wantListed: 1,
			expectCleanupAfter: true,
		},
		{
			name:           "lookup delivery isolated output error counts as paused",
			lookupErr:      fileLocalIO,
			wantOutcome:    DirectTreeOutcomePartial,
			wantDownloaded: 1, wantPaused: 1, wantListed: 1,
		},
		{
			name:        "open terminal session fault stops job without counting file outcome",
			openErr:     sessionTransportFailure(errors.New("disconnected")),
			wantOutcome: DirectTreeOutcomePaused,
		},
		{
			name:               "begin job-pausing output fault stops job without counting file outcome",
			beginErr:           outputPauseIO,
			wantOutcome:        DirectTreeOutcomePaused,
			wantListed:         1,
			expectCleanupAfter: true,
		},
		{
			name:               "begin file-local output fault without isolation pauses job uncounted",
			beginErr:           fileLocalIO,
			noIsolation:        true,
			wantOutcome:        DirectTreeOutcomePaused,
			wantListed:         1,
			expectCleanupAfter: true,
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
				targetOpen, openErr := NewOpenedRevision(transferID[RevisionHandle](seed+3), jobDescriptor(t, share, target, seed+4, chunk))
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
				outcomes.PausedFiles != test.wantPaused ||
				len(result.Files) != test.wantListed {
				t.Fatalf("result outcome=%v listed=%d outcomes=%+v exact=%t; want outcome=%v listed=%d downloaded=%d failed=%d paused=%d",
					result.Outcome, len(result.Files), outcomes, result.Progress.CountersExact,
					test.wantOutcome, test.wantListed, test.wantDownloaded, test.wantFailed, test.wantPaused)
			}

			targetID := diagnostics.Identity(target.Bytes()).Text()
			admittedIdx, cleanupIdx := -1, -1
			var admittedFailed, admittedPaused uint64
			for i, rec := range drainTestDiagnostics(stream) {
				payload := rec.Payload()
				if payload.Get("file_id").Text() != targetID {
					continue
				}
				switch payload.Get("stage").Text() {
				case TransferFileAdmitted.DiagnosticName():
					if payload.Get("failed").Bool() {
						admittedIdx = i
						tracedOutcomes := payload.Get("progress").Get("file_outcomes")
						admittedFailed = tracedOutcomes.Get("failed_files").Uint()
						admittedPaused = tracedOutcomes.Get("paused_files").Uint()
					}
				case TransferRevisionCleanupSettled.DiagnosticName():
					cleanupIdx = i
				}
			}
			if admittedIdx < 0 {
				t.Fatalf("missing failed file_admitted lifecycle trace for target file")
			}
			if admittedFailed != test.wantFailed || admittedPaused != test.wantPaused {
				t.Fatalf("file_admitted trace had stale counters: failed=%d paused=%d, want failed=%d paused=%d",
					admittedFailed, admittedPaused, test.wantFailed, test.wantPaused)
			}
			if test.expectCleanupAfter && (cleanupIdx < 0 || admittedIdx >= cleanupIdx) {
				t.Fatalf("trace order mismatch: file_admitted=%d revision_cleanup_settled=%d", admittedIdx, cleanupIdx)
			}
		})
	}

	t.Run("unadmitted outcome tracker saturates and flags inexact on overflow or invalid kind", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			seed    func(*FileOutcomeSummary)
			outcome unadmittedFileOutcome
			check   func(FileOutcomeSummary) bool
		}{
			{
				name:    "failed overflow",
				seed:    func(s *FileOutcomeSummary) { s.FailedFiles = math.MaxUint64 },
				outcome: unadmittedFileFailed,
				check:   func(s FileOutcomeSummary) bool { return s.FailedFiles == math.MaxUint64 },
			},
			{
				name:    "paused overflow",
				seed:    func(s *FileOutcomeSummary) { s.PausedFiles = math.MaxUint64 },
				outcome: unadmittedFilePaused,
				check:   func(s FileOutcomeSummary) bool { return s.PausedFiles == math.MaxUint64 },
			},
			{
				name:    "invalid zero kind",
				seed:    func(*FileOutcomeSummary) {},
				outcome: 0,
				check:   func(s FileOutcomeSummary) bool { return s == (FileOutcomeSummary{}) },
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				tracker := newReceiveProgressTracker()
				tc.seed(&tracker.snapshot.FileOutcomes)
				tracker.acceptUnadmittedFileOutcome(tc.outcome)
				snap := tracker.snapshotValue()
				if snap.CountersExact || !tc.check(snap.FileOutcomes) {
					t.Fatalf("snapshot=%+v, want inexact saturated outcome", snap)
				}
			})
		}
	})
}

func TestOnlySourceChangedFilesRequiresEveryInvariant(t *testing.T) {
	drift := mustSourceFault(fault.ScopeFileLocal, fault.SourceRevisionChanged)
	stale := mustCatalogFault(fault.ScopeDirectoryLocal, fault.CatalogDirectoryStale)
	session := mustSessionFault(fault.ScopeSessionTerminal, fault.SessionTransport)
	output := mustOutputFault(fault.ScopeFileLocal, fault.OutputStateIO)

	base := func() JobResult {
		return JobResult{
			Outcome: DirectTreeOutcomePartial, SourceDriftFault: drift,
			Files: []FileJobFailure{{Path: "d/b.txt", Stage: FailureRevisionOpen, Fault: drift}},
			Progress: ReceiveProgressSnapshot{
				Discovery: DiscoveryComplete, CountersExact: true,
				DiscoveredFiles: 2, PublishedFiles: 1,
				FileOutcomes: FileOutcomeSummary{DownloadedFiles: 1, FailedFiles: 1},
			},
		}
	}
	listed := func(r *JobResult, failure FileJobFailure) {
		r.Files = append(r.Files, failure)
		r.Progress.DiscoveredFiles++
	}
	for _, test := range []struct {
		name   string
		mutate func(*JobResult)
		want   bool
	}{
		{"only changed file", func(*JobResult) {}, true},
		{"paused outcome", func(r *JobResult) { r.Outcome = DirectTreeOutcomePaused }, false},
		{"failed outcome", func(r *JobResult) { r.Outcome = DirectTreeOutcomeFailed }, false},
		{"no failed files", func(r *JobResult) {
			r.Files = nil
			r.Progress.DiscoveredFiles = 1
		}, false},
		{"directory failure present", func(r *JobResult) {
			r.Directories = []DirectoryJobFailure{{Path: "d/sub", Fault: stale}}
		}, false},
		{"missing selection", func(r *JobResult) { r.SelectionResolutionFailure = ErrSelectionTargetMissing }, false},
		{"no drift fault", func(r *JobResult) { r.SourceDriftFault = fault.Fault{} }, false},
		{"termination interruption", func(r *JobResult) {
			r.TerminationCause, r.TerminationInterruption = context.Canceled, TransferInterruptionCanceled
		}, false},
		{"incomplete discovery", func(r *JobResult) { r.Progress.Discovery = DiscoveryOpen }, false},
		{"failed discovery", func(r *JobResult) { r.Progress.Discovery = DiscoveryFailed }, false},
		{"inexact counters", func(r *JobResult) { r.Progress.CountersExact = false }, false},
		{"omitted file failure", func(r *JobResult) { r.OmittedFileFailures = 1 }, false},
		{"omitted directory failure", func(r *JobResult) { r.OmittedDirectoryFailures = 1 }, false},
		{"tree settlement failure", func(r *JobResult) { r.SettlementFailure = errors.New("finalize") }, false},
		{"tree settlement fault", func(r *JobResult) { r.SettlementFault = output }, false},
		{"collision file present", func(r *JobResult) { r.Progress.FileOutcomes.CollisionFiles = 1 }, false},
		{"item blocked file present", func(r *JobResult) { r.Progress.FileOutcomes.ItemBlockedFiles = 1 }, false},
		{"published count mismatch", func(r *JobResult) { r.Progress.FileOutcomes.DownloadedFiles = 0 }, false},
		{"sibling session failure", func(r *JobResult) { listed(r, FileJobFailure{Path: "d/c.bin", Fault: session}) }, false},
		{"sibling output failure", func(r *JobResult) { listed(r, FileJobFailure{Path: "d/c.bin", Fault: output}) }, false},
		{"changed file with settlement fault", func(r *JobResult) { r.Files[0].SettlementFault = output }, false},
		{"changed file with file interruption", func(r *JobResult) { r.Files[0].Interruption = TransferInterruptionCanceled }, false},
		{"unchanged file unfinished", func(r *JobResult) { r.Progress.DiscoveredFiles++ }, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			result := base()
			test.mutate(&result)
			if got := result.OnlySourceChangedFiles(); got != test.want {
				t.Fatalf("OnlySourceChangedFiles() = %t, want %t", got, test.want)
			}
		})
	}
}

type rangeReaderFunc func(context.Context, RevisionHandle, content.FileRevisionDescriptor, content.Range, RangeSink) error

func (fn rangeReaderFunc) ReadRange(
	ctx context.Context, handle RevisionHandle, desc content.FileRevisionDescriptor, requested content.Range, sink RangeSink,
) error {
	return fn(ctx, handle, desc, requested, sink)
}

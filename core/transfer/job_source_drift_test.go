package transfer

import (
	"context"
	"errors"
	"math"
	"testing"

	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/content"
	"github.com/windshare/windshare/core/transfer/fault"
)

func TestTransferJobOnlySourceChangedItemsMatchesRuntimeOutcomes(t *testing.T) {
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
	if !pureOpenDrift.OnlySourceChangedItems() {
		t.Fatalf("pure open-time source drift returned false: %+v", pureOpenDrift)
	}
	assertFileOutcomeCounts(t, "pure open-time drift", pureOpenDrift, 1, 0)

	permanentSiblingFailure := runScenario(t, sourcePermanentFailure(errors.New("unreadable")), nil)
	if permanentSiblingFailure.OnlySourceChangedItems() {
		t.Fatalf("mixed drift with permanent sibling failure returned true: %+v", permanentSiblingFailure)
	}
	assertFileOutcomeCounts(t, "drift plus permanent open failure", permanentSiblingFailure, 2, 0)

	mixedSiblingFailure := runScenario(t, sourceUnavailableFailure(errors.New("busy")), nil)
	if mixedSiblingFailure.OnlySourceChangedItems() {
		t.Fatalf("mixed drift with transient sibling failure returned true: %+v", mixedSiblingFailure)
	}
	assertFileOutcomeCounts(t, "drift plus retryable open failure", mixedSiblingFailure, 2, 0)

	// Mid-transfer revision invalidation retires only the changed file and still
	// satisfies OnlySourceChangedItems when all other discovered files publish.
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
	if !invResult.OnlySourceChangedItems() {
		t.Fatalf("pure mid-transfer invalidation returned false: %+v", invResult)
	}
	assertFileOutcomeCounts(t, "mid-transfer invalidation", invResult, 1, 0)
}

func TestTransferJobOnlySourceChangedItemsCoversPausedSourceDrift(t *testing.T) {
	const chunk = uint64(catalog.MinChunkSize)
	window := uint64(defaultFileReadWindowBlocks) * chunk

	runMidTransfer := func(t *testing.T, size uint64, revisions RevisionClient, blocks RangeReader, extraEntries ...catalog.Entry) JobResult {
		t.Helper()
		share := transferID[catalog.ShareInstance](0xb1)
		root := transferID[catalog.DirectoryID](0xb2)
		good := transferID[catalog.FileID](0xb3)
		target := transferID[catalog.FileID](0xb4)
		entries := append([]catalog.Entry{
			jobEntry(t, good, "good.bin", chunk),
			jobEntry(t, target, "target.bin", size),
		}, extraEntries...)
		rules, err := NewSelectionRules(true, nil)
		if err != nil {
			t.Fatal(err)
		}
		job, err := newTestTransferJob(t, testTransferJobConfig{
			ShareInstance: share, SyntheticRoot: root, Rules: rules,
			Catalog: failingCatalog{
				snapshots: map[catalog.DirectoryID]catalog.DirectorySnapshot{
					root: jobSnapshot(t, share, root, 0xb9, entries...),
				},
				failures: make(map[catalog.DirectoryID]error),
			},
			Revisions: revisions, Blocks: blocks, Materializer: newJobOutput(share),
		})
		if err != nil {
			t.Fatal(err)
		}
		return job.Run(context.Background())
	}

	share := transferID[catalog.ShareInstance](0xb1)
	good := transferID[catalog.FileID](0xb3)
	target := transferID[catalog.FileID](0xb4)
	extra := transferID[catalog.FileID](0xb5)
	goodOpen, err := NewOpenedRevision(transferID[RevisionHandle](0xb6), jobDescriptor(t, share, good, 0xc1, chunk))
	if err != nil {
		t.Fatal(err)
	}

	t.Run("mid-transfer SourceRevisionChanged settles FilePaused and exhausts link", func(t *testing.T) {
		targetOpen, openErr := NewOpenedRevision(transferID[RevisionHandle](0xb7), jobDescriptor(t, share, target, 0xc2, chunk))
		if openErr != nil {
			t.Fatal(openErr)
		}
		result := runMidTransfer(t, chunk,
			&jobRevisionClient{
				opened:   map[catalog.FileID]OpenedRevision{good: goodOpen, target: targetOpen},
				failures: make(map[catalog.FileID]error),
			},
			rangeReaderFunc(func(ctx context.Context, handle RevisionHandle, desc content.FileRevisionDescriptor, requested content.Range, sink RangeSink) error {
				if desc.FileID() == target {
					return sourceChangedFailure(content.ErrRevisionStale)
				}
				return (scriptedRangeReader{}).ReadRange(ctx, handle, desc, requested, sink)
			}),
		)
		wantFault := mustSourceFault(fault.ScopeFileLocal, fault.SourceRevisionChanged)
		if !result.OnlySourceChangedItems() || len(result.Files) != 1 ||
			result.Files[0].Settlement.Kind() != FilePaused || result.Files[0].Fault != wantFault {
			t.Fatalf("mid-transfer SourceRevisionChanged: onlyChanged=%t result=%+v", result.OnlySourceChangedItems(), result)
		}
		assertFileOutcomeCounts(t, "mid-transfer SourceRevisionChanged", result, 0, 1)
	})

	t.Run("mismatched RevisionReopenedError settles FilePaused and exhausts link", func(t *testing.T) {
		size := 2 * window
		initialDesc := jobDescriptor(t, share, target, 0xc3, size)
		mismatchedDesc := jobDescriptor(t, share, target, 0xc4, size+1)
		targetOpen, openErr := NewOpenedRevision(transferID[RevisionHandle](0xb7), initialDesc)
		if openErr != nil {
			t.Fatal(openErr)
		}
		result := runMidTransfer(t, size,
			&jobRevisionClient{
				opened:   map[catalog.FileID]OpenedRevision{good: goodOpen, target: targetOpen},
				failures: make(map[catalog.FileID]error),
			},
			rangeReaderFunc(func(ctx context.Context, handle RevisionHandle, desc content.FileRevisionDescriptor, requested content.Range, sink RangeSink) error {
				if desc.FileID() == target && requested.Offset >= window {
					return content.NewRevisionReopenedError(desc, mismatchedDesc)
				}
				return (scriptedRangeReader{}).ReadRange(ctx, handle, desc, requested, sink)
			}),
		)
		wantFault := mustSourceFault(fault.ScopeFileLocal, fault.SourceRevisionChanged)
		if !result.OnlySourceChangedItems() || len(result.Files) != 1 ||
			result.Files[0].Settlement.Kind() != FilePaused || result.Files[0].Fault != wantFault {
			t.Fatalf("mismatched reopen: onlyChanged=%t result=%+v", result.OnlySourceChangedItems(), result)
		}
		assertFileOutcomeCounts(t, "mismatched reopen", result, 0, 1)
	})

	t.Run("readmission open SourceRevisionChanged preserves FilePaused and exhausts link", func(t *testing.T) {
		size := 2 * window
		descriptors := metadataRevisionDescriptors(t, share, target, size, 0xc5, 0xc6)
		revisions := &failSecondOpenRevisionClient{
			good:       goodOpen,
			targetFile: target,
			first:      descriptors[0],
			secondErr:  sourceChangedFailure(content.ErrRevisionStale),
		}
		result := runMidTransfer(t, size, revisions,
			rangeReaderFunc(func(ctx context.Context, handle RevisionHandle, desc content.FileRevisionDescriptor, requested content.Range, sink RangeSink) error {
				if desc.FileID() == target && requested.Offset >= window {
					return content.NewRevisionReopenedError(desc, descriptors[1])
				}
				return (scriptedRangeReader{}).ReadRange(ctx, handle, desc, requested, sink)
			}),
		)
		wantFault := mustSourceFault(fault.ScopeFileLocal, fault.SourceRevisionChanged)
		if !result.OnlySourceChangedItems() || len(result.Files) != 1 ||
			result.Files[0].Settlement.Kind() != FilePaused || result.Files[0].Fault != wantFault {
			t.Fatalf("readmit SourceRevisionChanged: onlyChanged=%t result=%+v", result.OnlySourceChangedItems(), result)
		}
		assertFileOutcomeCounts(t, "readmit SourceRevisionChanged", result, 0, 1)
	})

	t.Run("mid-transfer SourceUnavailable pause keeps link retryable beside drifted sibling", func(t *testing.T) {
		busyOpen, openErr := NewOpenedRevision(transferID[RevisionHandle](0xb8), jobDescriptor(t, share, extra, 0xc7, chunk))
		if openErr != nil {
			t.Fatal(openErr)
		}
		result := runMidTransfer(t, chunk,
			&jobRevisionClient{
				opened:   map[catalog.FileID]OpenedRevision{good: goodOpen, extra: busyOpen},
				failures: map[catalog.FileID]error{target: sourceChangedFailure(content.ErrRevisionStale)},
			},
			rangeReaderFunc(func(ctx context.Context, handle RevisionHandle, desc content.FileRevisionDescriptor, requested content.Range, sink RangeSink) error {
				if desc.FileID() == extra {
					return sourceUnavailableFailure(content.ErrSourceBusy)
				}
				return (scriptedRangeReader{}).ReadRange(ctx, handle, desc, requested, sink)
			}),
			jobEntry(t, extra, "busy.bin", chunk),
		)
		if result.OnlySourceChangedItems() {
			t.Fatalf("mixed drift plus paused SourceUnavailable returned true: %+v", result)
		}
		assertFileOutcomeCounts(t, "drift plus paused SourceUnavailable", result, 1, 1)
	})

	t.Run("unverifiable RevisionReopenedError pause keeps link retryable beside drifted sibling", func(t *testing.T) {
		noMetaPrev := jobDescriptor(t, share, extra, 0xc8, chunk)
		noMetaNext := jobDescriptor(t, share, extra, 0xc9, chunk)
		extraOpen, openErr := NewOpenedRevision(transferID[RevisionHandle](0xb8), noMetaPrev)
		if openErr != nil {
			t.Fatal(openErr)
		}
		result := runMidTransfer(t, chunk,
			&jobRevisionClient{
				opened:   map[catalog.FileID]OpenedRevision{good: goodOpen, extra: extraOpen},
				failures: map[catalog.FileID]error{target: sourceChangedFailure(content.ErrRevisionStale)},
			},
			rangeReaderFunc(func(ctx context.Context, handle RevisionHandle, desc content.FileRevisionDescriptor, requested content.Range, sink RangeSink) error {
				if desc.FileID() == extra {
					return content.NewRevisionReopenedError(desc, noMetaNext)
				}
				return (scriptedRangeReader{}).ReadRange(ctx, handle, desc, requested, sink)
			}),
			jobEntry(t, extra, "reopened.bin", chunk),
		)
		if result.OnlySourceChangedItems() {
			t.Fatalf("mixed drift plus unavailable reopen returned true: %+v", result)
		}
		assertFileOutcomeCounts(t, "drift plus unavailable reopen", result, 1, 1)
	})
}

type failSecondOpenRevisionClient struct {
	good       OpenedRevision
	targetFile catalog.FileID
	first      content.FileRevisionDescriptor
	secondErr  error
	opens      int
}

func (c *failSecondOpenRevisionClient) OpenRevision(_ context.Context, file catalog.FileID) (OpenedRevision, error) {
	if file == c.good.Descriptor.FileID() {
		return c.good, nil
	}
	if file != c.targetFile {
		return OpenedRevision{}, content.ErrRevisionNotFound
	}
	c.opens++
	if c.opens == 1 {
		return NewOpenedRevision(transferID[RevisionHandle](0xba), c.first)
	}
	return OpenedRevision{}, c.secondErr
}

func (c *failSecondOpenRevisionClient) ReleaseRevision(context.Context, RevisionHandle) error {
	return nil
}

// assertFileOutcomeCounts checks that every isolated file failure is reflected
// in FileOutcomeSummary, whether it failed before output admission or retired
// after admission.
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

func TestOnlySourceChangedItemsRequiresEveryInvariant(t *testing.T) {
	drift := mustSourceFault(fault.ScopeFileLocal, fault.SourceRevisionChanged)
	stale := mustCatalogFault(fault.ScopeDirectoryLocal, fault.CatalogDirectoryStale)
	unavailable := mustCatalogFault(fault.ScopeDirectoryLocal, fault.CatalogUnavailable)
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
		r.Progress.FileOutcomes.FailedFiles++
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
		{"stale directory with complete discovery", func(r *JobResult) {
			r.Directories = []DirectoryJobFailure{{Path: "d/sub", Stage: FailureDirectoryDiscovery, Fault: stale}}
		}, false},
		{"stale directory discovery", func(r *JobResult) {
			r.Directories = []DirectoryJobFailure{{Path: "d/sub", Stage: FailureDirectoryDiscovery, Fault: stale}}
			r.Progress.Discovery = DiscoveryFailed
		}, true},
		{"only stale directory discovery", func(r *JobResult) {
			r.Files = nil
			r.Progress.DiscoveredFiles = 1
			r.Progress.FileOutcomes.FailedFiles = 0
			r.Directories = []DirectoryJobFailure{{Path: "d/sub", Stage: FailureDirectoryDiscovery, Fault: stale}}
			r.Progress.Discovery = DiscoveryFailed
		}, true},
		{"stale directory with sibling file session failure", func(r *JobResult) {
			r.Directories = []DirectoryJobFailure{{Path: "d/sub", Stage: FailureDirectoryDiscovery, Fault: stale}}
			r.Progress.Discovery = DiscoveryFailed
			listed(r, FileJobFailure{Path: "d/c.bin", Fault: session})
		}, false},
		{"stale directory with unfinished unchanged file", func(r *JobResult) {
			r.Directories = []DirectoryJobFailure{{Path: "d/sub", Stage: FailureDirectoryDiscovery, Fault: stale}}
			r.Progress.Discovery = DiscoveryFailed
			r.Progress.DiscoveredFiles++
		}, false},
		{"directory failure carrying source file fault", func(r *JobResult) {
			r.Directories = []DirectoryJobFailure{{Path: "d/sub", Stage: FailureDirectoryDiscovery, Fault: drift}}
			r.Progress.Discovery = DiscoveryFailed
		}, false},
		{"file failure carrying catalog stale fault", func(r *JobResult) {
			r.Files[0].Fault = stale
		}, false},
		{"stale directory output failure", func(r *JobResult) {
			r.Directories = []DirectoryJobFailure{{Path: "d/sub", Stage: FailureDirectoryOutput, Fault: stale}}
			r.Progress.Discovery = DiscoveryFailed
		}, false},
		{"unavailable directory discovery", func(r *JobResult) {
			r.Directories = []DirectoryJobFailure{{Path: "d/sub", Stage: FailureDirectoryDiscovery, Fault: unavailable}}
			r.Progress.Discovery = DiscoveryFailed
		}, false},
		{"stale and unavailable directory discovery", func(r *JobResult) {
			r.Directories = []DirectoryJobFailure{
				{Path: "d/sub", Stage: FailureDirectoryDiscovery, Fault: stale},
				{Path: "d/other", Stage: FailureDirectoryDiscovery, Fault: unavailable},
			}
			r.Progress.Discovery = DiscoveryFailed
		}, false},
		{"stale directory with unattributed omitted directory failure", func(r *JobResult) {
			r.Directories = []DirectoryJobFailure{{Path: "d/sub", Stage: FailureDirectoryDiscovery, Fault: stale}}
			r.Progress.Discovery = DiscoveryFailed
			r.OmittedDirectoryFailures = 1
		}, false},
		{"attributed omitted stale directory failure", func(r *JobResult) {
			r.Directories = []DirectoryJobFailure{{Path: "d/sub", Stage: FailureDirectoryDiscovery, Fault: stale}}
			r.Progress.Discovery = DiscoveryFailed
			r.OmittedDirectoryFailures = 2
			r.sourceDrift = sourceDriftAccounting{
				recorded:           true,
				failedFiles:        1,
				sourceChangedFiles: 1,
				failedDirectories:  3,
				staleDirectories:   3,
			}
		}, true},
		{"partially attributed omitted stale directory failure", func(r *JobResult) {
			r.Directories = []DirectoryJobFailure{{Path: "d/sub", Stage: FailureDirectoryDiscovery, Fault: stale}}
			r.Progress.Discovery = DiscoveryFailed
			r.OmittedDirectoryFailures = 2
			r.sourceDrift = sourceDriftAccounting{
				recorded:           true,
				failedFiles:        1,
				sourceChangedFiles: 1,
				failedDirectories:  3,
				staleDirectories:   2,
			}
		}, false},
		{"attributed omitted changed file failure", func(r *JobResult) {
			r.OmittedFileFailures = 2
			r.sourceDrift = sourceDriftAccounting{
				recorded:           true,
				failedFiles:        3,
				sourceChangedFiles: 3,
			}
			r.Progress.DiscoveredFiles += 2
			r.Progress.FileOutcomes.FailedFiles += 2
		}, true},
		{"saturated omitted file failure", func(r *JobResult) {
			r.OmittedFileFailures = math.MaxUint64
			r.sourceDrift = sourceDriftAccounting{
				recorded:           true,
				saturated:          true,
				failedFiles:        math.MaxUint64,
				sourceChangedFiles: math.MaxUint64,
			}
		}, false},
		{"rejected file anchor drift", func(r *JobResult) {
			r.Files = nil
			r.SourceDriftFault = stale
			r.Progress.Discovery = DiscoveryFailed
			r.Progress.DiscoveredFiles = 1
			r.Progress.PublishedFiles = 0
			r.Progress.FileOutcomes = FileOutcomeSummary{}
			r.sourceDrift = sourceDriftAccounting{
				recorded:            true,
				rejectedAnchorFiles: 1,
			}
		}, true},
		{"rejected directory anchor drift", func(r *JobResult) {
			r.Files = nil
			r.SourceDriftFault = stale
			r.Progress.Discovery = DiscoveryFailed
			r.Progress.DiscoveredFiles = 2
			r.Progress.PublishedFiles = 0
			r.Progress.FileOutcomes = FileOutcomeSummary{}
			r.sourceDrift = sourceDriftAccounting{
				recorded:                  true,
				rejectedAnchorDirectories: 1,
				rejectedAnchorFiles:       2,
			}
		}, true},
		{"rejected anchor with complete discovery", func(r *JobResult) {
			r.sourceDrift = sourceDriftAccounting{
				recorded:            true,
				failedFiles:         1,
				sourceChangedFiles:  1,
				rejectedAnchorFiles: 1,
			}
			r.Progress.DiscoveredFiles++
		}, false},
		{"missing selection error", func(r *JobResult) { r.SelectionResolutionFailure = ErrSelectionTargetMissing }, false},
		{"missing selection reason", func(r *JobResult) { r.SelectionFailureReason = SelectionFailureTargetMissing }, false},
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
		{"only paused changed file", func(r *JobResult) {
			r.Files[0].Stage = FailureBlockTransfer
			r.Progress.FileOutcomes.FailedFiles = 0
			r.Progress.FileOutcomes.PausedFiles = 1
		}, true},
		{"failed and paused changed files", func(r *JobResult) {
			r.Files = append(r.Files, FileJobFailure{Path: "d/c.txt", Stage: FailureBlockTransfer, Fault: drift})
			r.Progress.DiscoveredFiles++
			r.Progress.FileOutcomes.PausedFiles = 1
		}, true},
		{"unaccounted paused file present", func(r *JobResult) { r.Progress.FileOutcomes.PausedFiles = 1 }, false},
		{"unaccounted file failure count", func(r *JobResult) { r.Progress.FileOutcomes.FailedFiles = 0 }, false},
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
			if got := result.OnlySourceChangedItems(); got != test.want {
				t.Fatalf("OnlySourceChangedItems() = %t, want %t", got, test.want)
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

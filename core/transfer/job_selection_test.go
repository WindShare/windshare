package transfer

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/transfer/fault"
)

type nilReleaseCatalog struct{ err error }

func (catalogSource nilReleaseCatalog) AcquireDirectory(
	context.Context,
	catalog.DirectoryID,
) (catalog.DirectorySnapshot, func(), error) {
	return catalog.DirectorySnapshot{}, nil, catalogSource.err
}

func (nilReleaseCatalog) OpenDirectoryPages(
	context.Context,
	catalog.DirectoryID,
	catalog.PageReadMode,
) (catalog.DirectoryPageCursor, error) {
	return nil, nil
}

type prefixFailureCatalog struct {
	root      catalog.DirectoryID
	branch    catalog.DirectoryID
	rootPages catalog.DirectorySnapshot
	first     catalog.CatalogPage
	failure   error
}

func (source prefixFailureCatalog) OpenDirectoryPages(
	_ context.Context,
	directory catalog.DirectoryID,
	_ catalog.PageReadMode,
) (catalog.DirectoryPageCursor, error) {
	switch directory {
	case source.root:
		return snapshotPages(source.rootPages), nil
	case source.branch:
		return &prefixFailureCursor{first: source.first, failure: source.failure}, nil
	default:
		return nil, sessionProtocolFailure(ErrCatalogIdentity)
	}
}

type prefixFailureCursor struct {
	first   catalog.CatalogPage
	failure error
	step    uint8
}

func (cursor *prefixFailureCursor) Next(ctx context.Context) (catalog.CatalogPage, bool, error) {
	if err := ctx.Err(); err != nil {
		return catalog.CatalogPage{}, false, err
	}
	if cursor.step == 0 {
		cursor.step++
		return cursor.first, true, nil
	}
	return catalog.CatalogPage{}, false, cursor.failure
}

func (*prefixFailureCursor) Close() error { return nil }

type rootPrefixFailureCatalog struct {
	directory catalog.DirectoryID
	first     catalog.CatalogPage
	failure   error
}

func (source rootPrefixFailureCatalog) OpenDirectoryPages(
	_ context.Context,
	directory catalog.DirectoryID,
	_ catalog.PageReadMode,
) (catalog.DirectoryPageCursor, error) {
	if directory != source.directory {
		return nil, sessionProtocolFailure(ErrCatalogIdentity)
	}
	return &prefixFailureCursor{first: source.first, failure: source.failure}, nil
}

func TestTransferJobRejectsMissingCatalogLeaseOnFailurePath(t *testing.T) {
	share := transferID[catalog.ShareInstance](146)
	root := transferID[catalog.DirectoryID](147)
	rules, _ := NewSelectionRules(true, nil)
	job, err := newTestTransferJob(t, testTransferJobConfig{
		ShareInstance: share, SyntheticRoot: root, Rules: rules,
		Catalog:   nilReleaseCatalog{err: catalogDirectoryFailure(fault.CatalogUnavailable, errors.New("directory unavailable"))},
		Revisions: &jobRevisionClient{}, Blocks: scriptedRangeReader{}, Materializer: newJobOutput(share),
	})
	if err != nil {
		t.Fatal(err)
	}
	result := job.Run(context.Background())
	if result.Outcome != DirectTreeOutcomePaused || result.TerminationFault != fault.DependencyContractFault() ||
		!isJobTerminalError(result.TerminationCause) {
		t.Fatalf("result=%+v", result)
	}
}

func TestTransferJobRollsBackSelectedPrefixOfFailedGeneration(t *testing.T) {
	share := transferID[catalog.ShareInstance](140)
	root := transferID[catalog.DirectoryID](141)
	branch := transferID[catalog.DirectoryID](142)
	sibling := transferID[catalog.FileID](144)
	// Keep the failed prefix distinct from the surviving sibling. Identity claims
	// are rejected at discovery time, before a failed branch can be isolated.
	partial := transferID[catalog.FileID](143)
	first, _, err := catalog.NewCatalogPage(catalog.CatalogPageSpec{
		ShareInstance: share,
		DirectoryID:   branch,
		Generation:    transferID[catalog.DirectoryGeneration](2),
		PageCount:     2,
		Entries:       []catalog.Entry{jobEntry(t, partial, "partial.bin", 0)},
	})
	if err != nil {
		t.Fatal(err)
	}
	rules, _ := NewSelectionRules(true, nil)
	descriptor := jobDescriptor(t, share, sibling, 1, 0)
	opened, _ := NewOpenedRevision(transferID[RevisionHandle](145), descriptor)
	revisions := &jobRevisionClient{
		opened:   map[catalog.FileID]OpenedRevision{sibling: opened},
		failures: make(map[catalog.FileID]error),
	}
	output := newJobOutput(share)
	job, err := newTestTransferJob(t, testTransferJobConfig{
		ShareInstance: share,
		SyntheticRoot: root,
		Rules:         rules,
		Catalog: prefixFailureCatalog{
			root: root, branch: branch,
			rootPages: jobSnapshot(
				t, share, root, 1,
				jobDirectoryEntry(t, branch, "branch"),
				jobEntry(t, sibling, "sibling.bin", 0),
			),
			first: first, failure: catalogDirectoryFailure(fault.CatalogUnavailable, errors.New("second page unavailable")),
		},
		Revisions:    revisions,
		Blocks:       scriptedRangeReader{},
		Materializer: output,
	})
	if err != nil {
		t.Fatal(err)
	}

	result := job.Run(context.Background())
	if result.Outcome != DirectTreeOutcomePartial || result.SucceededFiles != 1 ||
		len(result.Directories) != 1 || len(result.Files) != 0 ||
		!slices.Equal(revisions.order, []catalog.FileID{sibling}) ||
		!slices.Equal(output.directories, []string{"windshare"}) ||
		!slices.Equal(output.finalized, []string{"windshare"}) {
		t.Fatalf("result=%+v revision opens=%v directories=%v finalized=%v", result, revisions.order, output.directories, output.finalized)
	}
}

func TestTransferJobPausesWithoutAdmittingFailedRootPrefix(t *testing.T) {
	share := transferID[catalog.ShareInstance](130)
	root := transferID[catalog.DirectoryID](131)
	file := transferID[catalog.FileID](132)
	first, _, err := catalog.NewCatalogPage(catalog.CatalogPageSpec{
		ShareInstance: share,
		DirectoryID:   root,
		Generation:    transferID[catalog.DirectoryGeneration](2),
		PageCount:     2,
		Entries:       []catalog.Entry{jobEntry(t, file, "prefix.bin", 0)},
	})
	if err != nil {
		t.Fatal(err)
	}
	rules, _ := NewSelectionRules(true, nil)
	revisions := &jobRevisionClient{opened: make(map[catalog.FileID]OpenedRevision), failures: make(map[catalog.FileID]error)}
	output := newJobOutput(share)
	job, err := newTestTransferJob(t, testTransferJobConfig{
		ShareInstance: share,
		SyntheticRoot: root,
		Rules:         rules,
		Catalog: rootPrefixFailureCatalog{
			directory: root, first: first,
			failure: catalogDirectoryFailure(fault.CatalogUnavailable, errors.New("root terminal page unavailable")),
		},
		Revisions:    revisions,
		Blocks:       scriptedRangeReader{},
		Materializer: output,
	})
	if err != nil {
		t.Fatal(err)
	}

	result := job.Run(context.Background())
	if result.Outcome != DirectTreeOutcomePaused || len(result.Directories) != 1 ||
		result.TerminationFault != mustCatalogFault(fault.ScopeSessionTerminal, fault.CatalogInvalidGeneration) ||
		len(revisions.order) != 0 || output.pauseCalls != 1 || output.completeCalls != 0 {
		t.Fatalf("result=%+v revision opens=%v", result, revisions.order)
	}
}

func TestTransferJobPausesWhenRootAdmissionFailsEvenIfFilesAreIsolatable(t *testing.T) {
	share := transferID[catalog.ShareInstance](133)
	output := newJobOutput(share)
	output.ensureFailures = map[string]error{"windshare": errors.New("root output authority unavailable")}
	revisions := &jobRevisionClient{}
	job, _ := branchJob(t, output, revisions, scriptedRangeReader{})

	result := job.Run(context.Background())
	if result.Outcome != DirectTreeOutcomePaused || result.TerminationCause == nil ||
		len(result.Directories) != 0 || len(result.Files) != 0 || result.SucceededFiles != 0 ||
		len(revisions.order) != 0 || len(revisions.released) != 0 ||
		output.pauseCalls != 1 || output.completeCalls != 0 {
		t.Fatalf("root admission result=%+v revisions=%v released=%v pause=%d complete=%d", result, revisions.order, revisions.released, output.pauseCalls, output.completeCalls)
	}
}

func TestTransferJobAppliesSyntheticRootOverrideToProbeAndExecution(t *testing.T) {
	for _, selected := range []bool{true, false} {
		name := "deselected"
		if selected {
			name = "selected"
		}
		t.Run(name, func(t *testing.T) {
			share := transferID[catalog.ShareInstance](170)
			root := transferID[catalog.DirectoryID](171)
			file := transferID[catalog.FileID](172)
			rules, _ := NewSelectionRules(!selected, []SelectionOverride{{DirectoryID: root, Selected: selected}})
			revisions := &jobRevisionClient{
				opened: make(map[catalog.FileID]OpenedRevision), failures: make(map[catalog.FileID]error),
			}
			if selected {
				descriptor := jobDescriptor(t, share, file, 1, 0)
				revisions.opened[file], _ = NewOpenedRevision(transferID[RevisionHandle](173), descriptor)
			}
			output := newJobOutput(share)
			job, err := newTestTransferJob(t, testTransferJobConfig{
				ShareInstance: share, SyntheticRoot: root, Rules: rules,
				Catalog: failingCatalog{
					snapshots: map[catalog.DirectoryID]catalog.DirectorySnapshot{
						root: jobSnapshot(t, share, root, 1, jobEntry(t, file, "root.bin", 0)),
					}, failures: make(map[catalog.DirectoryID]error),
				},
				Revisions: revisions, Blocks: scriptedRangeReader{}, Materializer: output,
			})
			if err != nil {
				t.Fatal(err)
			}
			updates := job.ProgressSnapshots()
			result := job.Run(context.Background())
			var admission ReceiveProgressSnapshot
			for measure := range updates {
				admission = measure
			}
			var wantFiles uint64
			if selected {
				wantFiles = 1
			}
			if result.Outcome != DirectTreeOutcomeSuccess || result.SucceededFiles != wantFiles ||
				result.Progress.DiscoveredFiles != wantFiles || admission.DiscoveredFiles != wantFiles ||
				result.Progress.ConnectionSizeClass() != ConnectionSizeSmall || admission.ConnectionSizeClass() != ConnectionSizeSmall {
				t.Fatalf("outcome=%v succeeded=%d want=%d term=%v settleFailure=%v settlement=%v files=%+v dirs=%+v measure=%+v admission=%+v output=%+v", result.Outcome, result.SucceededFiles, wantFiles, result.TerminationCause, result.SettlementFailure, result.Settlement, result.Files, result.Directories, result.Progress, admission, output)
			}
		})
	}
}

func TestTransferJobPreservesParentCancellationCauseWithoutSelection(t *testing.T) {
	share := transferID[catalog.ShareInstance](181)
	root := transferID[catalog.DirectoryID](182)
	rules, _ := NewSelectionRules(false, nil)
	job, err := newTestTransferJob(t, testTransferJobConfig{
		ShareInstance: share, SyntheticRoot: root, Rules: rules,
		Catalog:   failingCatalog{snapshots: make(map[catalog.DirectoryID]catalog.DirectorySnapshot), failures: make(map[catalog.DirectoryID]error)},
		Revisions: &jobRevisionClient{}, Blocks: scriptedRangeReader{}, Materializer: newJobOutput(share),
	})
	if err != nil {
		t.Fatal(err)
	}
	cause := errors.New("caller stopped this job")
	ctx, cancel := context.WithCancelCause(context.Background())
	cancel(cause)
	result := job.Run(ctx)
	if result.Outcome != DirectTreeOutcomePaused || !errors.Is(result.TerminationCause, context.Canceled) ||
		result.TerminationFault.Valid() {
		t.Fatalf("result=%+v", result)
	}
}

func TestTransferJobMaterializesOnlyAuthenticatedSelectedOutput(t *testing.T) {
	t.Run("file target materializes only authenticated selected ancestors", func(t *testing.T) {
		share := transferID[catalog.ShareInstance](150)
		root := transferID[catalog.DirectoryID](151)
		wanted := transferID[catalog.DirectoryID](152)
		unrelated := transferID[catalog.DirectoryID](153)
		file := transferID[catalog.FileID](154)
		rules, _ := NewSelectionRules(false, []SelectionOverride{{FileID: file, Selected: true}})
		descriptor := jobDescriptor(t, share, file, 1, 0)
		opened, _ := NewOpenedRevision(transferID[RevisionHandle](155), descriptor)
		output := newJobOutput(share)
		output.ensureFailures = map[string]error{"windshare/unrelated": errors.New("unrelated output must remain virtual")}
		job, err := newTestTransferJob(t, testTransferJobConfig{
			ShareInstance: share, SyntheticRoot: root, Rules: rules,
			Catalog: failingCatalog{
				snapshots: map[catalog.DirectoryID]catalog.DirectorySnapshot{
					root:      jobSnapshot(t, share, root, 1, jobDirectoryEntry(t, unrelated, "unrelated"), jobDirectoryEntry(t, wanted, "wanted")),
					wanted:    jobSnapshot(t, share, wanted, 2, jobEntry(t, file, "file.bin", 0)),
					unrelated: jobSnapshot(t, share, unrelated, 3),
				},
				failures: make(map[catalog.DirectoryID]error),
			},
			Revisions: &jobRevisionClient{
				opened: map[catalog.FileID]OpenedRevision{file: opened}, failures: make(map[catalog.FileID]error),
			},
			Blocks: scriptedRangeReader{}, Materializer: output,
		})
		if err != nil {
			t.Fatal(err)
		}
		result := job.Run(context.Background())
		if result.Outcome != DirectTreeOutcomeSuccess || result.SucceededFiles != 1 {
			t.Fatalf("result=%+v", result)
		}
		if !slices.Equal(output.directories, []string{"windshare", "windshare/wanted"}) || !slices.Equal(output.finalized, []string{"windshare/wanted", "windshare"}) {
			t.Fatalf("directories=%v finalized=%v", output.directories, output.finalized)
		}
	})

	t.Run("revision failure leaves discovery ancestors virtual", func(t *testing.T) {
		share := transferID[catalog.ShareInstance](156)
		root := transferID[catalog.DirectoryID](157)
		folder := transferID[catalog.DirectoryID](158)
		file := transferID[catalog.FileID](159)
		rules, _ := NewSelectionRules(false, []SelectionOverride{{FileID: file, Selected: true}})
		output := newJobOutput(share)
		job, _ := newTestTransferJob(t, testTransferJobConfig{
			ShareInstance: share, SyntheticRoot: root, Rules: rules,
			Catalog: failingCatalog{
				snapshots: map[catalog.DirectoryID]catalog.DirectorySnapshot{
					root:   jobSnapshot(t, share, root, 1, jobDirectoryEntry(t, folder, "folder")),
					folder: jobSnapshot(t, share, folder, 2, jobEntry(t, file, "missing.bin", 0)),
				}, failures: make(map[catalog.DirectoryID]error),
			},
			Revisions: &jobRevisionClient{
				opened:   make(map[catalog.FileID]OpenedRevision),
				failures: map[catalog.FileID]error{file: sourceUnavailableFailure(errors.New("revision unavailable"))},
			},
			Blocks: scriptedRangeReader{}, Materializer: output,
		})
		result := job.Run(context.Background())
		if result.Outcome != DirectTreeOutcomePartial || len(result.Files) != 1 ||
			!slices.Equal(output.directories, []string{"windshare", "windshare/folder"}) || !slices.Equal(output.finalized, []string{"windshare/folder", "windshare"}) {
			t.Fatalf("result=%+v directories=%v finalized=%v", result, output.directories, output.finalized)
		}
	})
}

func TestTransferJobSelectedDirectoryRequiresSuccessfulGenerationBeforeOutput(t *testing.T) {
	share := transferID[catalog.ShareInstance](160)
	root := transferID[catalog.DirectoryID](161)
	empty := transferID[catalog.DirectoryID](162)
	failed := transferID[catalog.DirectoryID](163)
	rules, _ := NewSelectionRules(false, []SelectionOverride{
		{DirectoryID: empty, Selected: true}, {DirectoryID: failed, Selected: true},
	})
	output := newJobOutput(share)
	job, _ := newTestTransferJob(t, testTransferJobConfig{
		ShareInstance: share, SyntheticRoot: root, Rules: rules,
		Catalog: failingCatalog{
			snapshots: map[catalog.DirectoryID]catalog.DirectorySnapshot{
				root:  jobSnapshot(t, share, root, 1, jobDirectoryEntry(t, empty, "empty"), jobDirectoryEntry(t, failed, "failed")),
				empty: jobSnapshot(t, share, empty, 2),
			},
			failures: map[catalog.DirectoryID]error{failed: catalogDirectoryFailure(fault.CatalogUnavailable, errors.New("directory unavailable"))},
		},
		Revisions: &jobRevisionClient{}, Blocks: scriptedRangeReader{}, Materializer: output,
	})
	result := job.Run(context.Background())
	if result.Outcome != DirectTreeOutcomePartial || len(result.Directories) != 1 || result.Progress.ConnectionSizeClass() != ConnectionSizeUnknown {
		t.Fatalf("result=%+v", result)
	}
	if !slices.Equal(output.directories, []string{"windshare", "windshare/empty"}) ||
		!slices.Equal(output.finalized, []string{"windshare/empty", "windshare"}) {
		t.Fatalf("directories=%v finalized=%v", output.directories, output.finalized)
	}
}

func TestTransferJobMissingOpaqueTargetsRemainKindSafe(t *testing.T) {
	share := transferID[catalog.ShareInstance](164)
	root := transferID[catalog.DirectoryID](165)
	collidingDirectory := transferID[catalog.DirectoryID](166)
	collidingFile := catalog.FileID(collidingDirectory)
	rules, _ := NewSelectionRules(false, []SelectionOverride{{FileID: collidingFile, Selected: true}})
	output := newJobOutput(share)
	job, _ := newTestTransferJob(t, testTransferJobConfig{
		ShareInstance: share, SyntheticRoot: root, Rules: rules,
		Catalog: failingCatalog{
			snapshots: map[catalog.DirectoryID]catalog.DirectorySnapshot{
				root:               jobSnapshot(t, share, root, 1, jobDirectoryEntry(t, collidingDirectory, "directory")),
				collidingDirectory: jobSnapshot(t, share, collidingDirectory, 2),
			}, failures: make(map[catalog.DirectoryID]error),
		},
		Revisions: &jobRevisionClient{}, Blocks: scriptedRangeReader{}, Materializer: output,
	})
	result := job.Run(context.Background())
	if result.Outcome != DirectTreeOutcomePartial || result.TerminationCause != nil ||
		len(result.Directories) != 0 || result.SelectionFailureReason != SelectionFailureTargetMissing ||
		!errors.Is(result.SelectionResolutionFailure, ErrSelectionTargetMissing) ||
		!result.ProvesMissingSelection() || !result.OnlyMissingSelectionTargets() ||
		output.aborted || output.pauseCalls != 0 || output.completeCalls != 1 ||
		!slices.Equal(output.directories, []string{"windshare"}) || !slices.Equal(output.finalized, []string{"windshare"}) {
		t.Fatalf("result=%+v", result)
	}
}

func TestTransferJobMissingOpaqueDirectoryTargetAborts(t *testing.T) {
	share := transferID[catalog.ShareInstance](167)
	root := transferID[catalog.DirectoryID](168)
	missing := transferID[catalog.DirectoryID](169)
	rules, _ := NewSelectionRules(false, []SelectionOverride{{DirectoryID: missing, Selected: true}})
	output := newJobOutput(share)
	job, _ := newTestTransferJob(t, testTransferJobConfig{
		ShareInstance: share, SyntheticRoot: root, Rules: rules,
		Catalog: failingCatalog{
			snapshots: map[catalog.DirectoryID]catalog.DirectorySnapshot{root: jobSnapshot(t, share, root, 1)},
			failures:  make(map[catalog.DirectoryID]error),
		},
		Revisions: &jobRevisionClient{}, Blocks: scriptedRangeReader{}, Materializer: output,
	})
	result := job.Run(context.Background())
	if result.Outcome != DirectTreeOutcomePartial || result.TerminationCause != nil ||
		len(result.Directories) != 0 || result.SelectionFailureReason != SelectionFailureTargetMissing ||
		!errors.Is(result.SelectionResolutionFailure, ErrSelectionTargetMissing) ||
		!result.ProvesMissingSelection() || !result.OnlyMissingSelectionTargets() ||
		result.MissingSelections != nil ||
		output.aborted || output.pauseCalls != 0 || output.completeCalls != 1 ||
		!slices.Equal(output.directories, []string{"windshare"}) || !slices.Equal(output.finalized, []string{"windshare"}) {
		t.Fatalf("result=%+v", result)
	}
}

func TestTransferJobUnmatchedFileBelowFailedDirectoryRemainsUnknown(t *testing.T) {
	share := transferID[catalog.ShareInstance](174)
	root := transferID[catalog.DirectoryID](175)
	branch := transferID[catalog.DirectoryID](176)
	file := transferID[catalog.FileID](177)
	rules, _ := NewSelectionRules(false, []SelectionOverride{{FileID: file, Selected: true}})
	output := newJobOutput(share)
	job, _ := newTestTransferJob(t, testTransferJobConfig{
		ShareInstance: share, SyntheticRoot: root, Rules: rules,
		Catalog: failingCatalog{
			snapshots: map[catalog.DirectoryID]catalog.DirectorySnapshot{
				root: jobSnapshot(t, share, root, 1, jobDirectoryEntry(t, branch, "branch")),
			},
			failures: map[catalog.DirectoryID]error{branch: catalogDirectoryFailure(fault.CatalogUnavailable, errors.New("branch unavailable"))},
		},
		Revisions: &jobRevisionClient{}, Blocks: scriptedRangeReader{}, Materializer: output,
	})
	updates := job.ProgressSnapshots()
	result := job.Run(context.Background())
	var admission ReceiveProgressSnapshot
	for measure := range updates {
		admission = measure
	}
	if result.Outcome != DirectTreeOutcomePartial || result.TerminationCause != nil ||
		result.Progress.ConnectionSizeClass() != ConnectionSizeUnknown || admission.ConnectionSizeClass() != ConnectionSizeUnknown ||
		!slices.Equal(output.directories, []string{"windshare"}) || !slices.Equal(output.finalized, []string{"windshare"}) {
		t.Fatalf("result=%+v admission=%+v directories=%v finalized=%v", result, admission, output.directories, output.finalized)
	}
}

func TestTransferJobMissingPathDescendantLeavesAncestorVirtual(t *testing.T) {
	share := transferID[catalog.ShareInstance](178)
	root := transferID[catalog.DirectoryID](179)
	folder := transferID[catalog.DirectoryID](180)
	rules, _ := NewPathSelectionRules([]string{"folder/missing.bin"})
	output := newJobOutput(share)
	job, _ := newTestTransferJob(t, testTransferJobConfig{
		ShareInstance: share, SyntheticRoot: root, Rules: rules,
		Catalog: failingCatalog{
			snapshots: map[catalog.DirectoryID]catalog.DirectorySnapshot{
				root:   jobSnapshot(t, share, root, 1, jobDirectoryEntry(t, folder, "folder")),
				folder: jobSnapshot(t, share, folder, 2),
			}, failures: make(map[catalog.DirectoryID]error),
		},
		Revisions: &jobRevisionClient{}, Blocks: scriptedRangeReader{}, Materializer: output,
	})
	result := job.Run(context.Background())
	if result.Outcome != DirectTreeOutcomePartial || result.TerminationCause != nil ||
		len(result.Directories) != 0 || result.SelectionFailureReason != SelectionFailureTargetMissing ||
		!errors.Is(result.SelectionResolutionFailure, ErrSelectionTargetMissing) ||
		!result.ProvesMissingSelection() || !result.OnlyMissingSelectionTargets() ||
		output.aborted || output.pauseCalls != 0 || output.completeCalls != 1 ||
		!slices.Equal(output.directories, []string{"windshare"}) || !slices.Equal(output.finalized, []string{"windshare"}) {
		t.Fatalf("result=%+v directories=%v finalized=%v", result, output.directories, output.finalized)
	}
}

type spoofedSelectionMissingError struct{}

func (spoofedSelectionMissingError) Error() string        { return "spoofed selection error" }
func (spoofedSelectionMissingError) Is(target error) bool { return target == ErrSelectionTargetMissing }

func TestJobResultOnlyMissingSelectionTargets(t *testing.T) {
	partial, err := NewDirectTreeSettlement(DirectTreeSettlementPartial)
	if err != nil {
		t.Fatal(err)
	}
	failed, err := NewDirectTreeSettlement(DirectTreeSettlementFailed)
	if err != nil {
		t.Fatal(err)
	}
	drift, err := fault.NewSource(fault.ScopeFileLocal, fault.SourceRevisionChanged)
	if err != nil {
		t.Fatal(err)
	}
	base := func() JobResult {
		return JobResult{
			Outcome:                    DirectTreeOutcomePartial,
			Settlement:                 partial,
			SelectionFailureReason:     SelectionFailureTargetMissing,
			SelectionResolutionFailure: ErrSelectionTargetMissing,
			MissingSelections:          []MissingSelection{{Path: "src/nope"}},
			SucceededFiles:             2,
			Progress: ReceiveProgressSnapshot{
				Discovery:                DiscoveryComplete,
				CountersExact:            true,
				DiscoveredFiles:          2,
				DiscoveredBytes:          10,
				PublishedFiles:           2,
				PublishedBytes:           10,
				PreviouslyPublishedBytes: 4,
				VerifiedBytes:            6,
				NewlyVerifiedBytes:       6,
				FileOutcomes: FileOutcomeSummary{
					PreviouslyPublishedFiles: 1,
					ResumedFiles:             1,
				},
			},
		}
	}
	for _, tc := range []struct {
		name            string
		mutate          func(*JobResult)
		wantPublished   bool
		wantProves      bool
		wantOnlyMissing bool
	}{
		{"all matched files published including prior delivery and resume", func(*JobResult) {}, true, true, true},
		{"authoritative reason proves missing without diagnostic error text", func(r *JobResult) {
			r.SelectionResolutionFailure = nil
		}, true, true, true},
		{"zero matched files with missing target", func(r *JobResult) {
			r.SucceededFiles = 0
			r.Progress = ReceiveProgressSnapshot{Discovery: DiscoveryComplete, CountersExact: true}
		}, true, true, true},
		{"source omissions alongside missing target", func(r *JobResult) {
			r.Progress.SourceOmittedEntries = 1
		}, true, true, true},
		{"reusable partial ranges remain", func(r *JobResult) {
			r.Progress.RestartReusableBytes = 1
		}, false, true, false},
		{"file outcome published count disagrees with published files", func(r *JobResult) {
			r.Progress.FileOutcomes.ResumedFiles = 0
		}, false, true, false},
		{"revision conflict sub-counter set", func(r *JobResult) {
			r.Progress.FileOutcomes.RevisionConflictFiles = 1
		}, false, true, false},
		{"checkpoint invalid sub-counter set", func(r *JobResult) {
			r.Progress.FileOutcomes.CheckpointInvalidFiles = 1
		}, false, true, false},
		{"owned object unknown sub-counter set", func(r *JobResult) {
			r.Progress.FileOutcomes.OwnedObjectUnknownFiles = 1
		}, false, true, false},
		{"unpublished matched file", func(r *JobResult) {
			r.Progress.DiscoveredFiles = 3
			r.Progress.DiscoveredBytes = 12
			r.Progress.FileOutcomes.PausedFiles = 1
		}, false, true, false},
		{"source drift present", func(r *JobResult) {
			r.SourceDriftFault = drift
		}, false, true, false},
		{"incomplete discovery", func(r *JobResult) {
			r.Progress.Discovery = DiscoveryFailed
		}, false, false, false},
		{"failed settlement", func(r *JobResult) {
			r.Settlement = failed
		}, true, true, false},
		{"spoofed error wrapper without authoritative reason", func(r *JobResult) {
			r.SelectionFailureReason = 0
			r.SelectionResolutionFailure = spoofedSelectionMissingError{}
		}, true, false, false},
		{"sentinel error without authoritative reason", func(r *JobResult) {
			r.SelectionFailureReason = 0
		}, true, false, false},
		{"invalid selection failure reason", func(r *JobResult) {
			r.SelectionFailureReason = SelectionFailureReason(99)
		}, true, false, false},
		{"non-missing selection error", func(r *JobResult) {
			r.SelectionFailureReason = 0
			r.SelectionResolutionFailure = errors.New("other selection failure")
		}, true, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result := base()
			tc.mutate(&result)
			if got := result.PublishedEveryDiscoveredFile(); got != tc.wantPublished {
				t.Fatalf("PublishedEveryDiscoveredFile() = %t, want %t (result=%+v)", got, tc.wantPublished, result)
			}
			if got := result.ProvesMissingSelection(); got != tc.wantProves {
				t.Fatalf("ProvesMissingSelection() = %t, want %t (result=%+v)", got, tc.wantProves, result)
			}
			if got := result.OnlyMissingSelectionTargets(); got != tc.wantOnlyMissing {
				t.Fatalf("OnlyMissingSelectionTargets() = %t, want %t (result=%+v)", got, tc.wantOnlyMissing, result)
			}
		})
	}
}

func TestJobResultFailedPostPublicationSettlement(t *testing.T) {
	outputIO := mustOutputFault(fault.ScopeOutputPause, fault.OutputStateIO)
	base := func() JobResult {
		return JobResult{
			Outcome:           DirectTreeOutcomePaused,
			SettlementFailure: fault.Wrap(outputIO, errors.New("retire failed")),
			SettlementFault:   outputIO,
			SucceededFiles:    1,
			Progress: ReceiveProgressSnapshot{
				Discovery:       DiscoveryComplete,
				CountersExact:   true,
				DiscoveredFiles: 1,
				DiscoveredBytes: 128,
				PublishedFiles:  1,
				PublishedBytes:  128,
				VerifiedBytes:   128,
				FileOutcomes:    FileOutcomeSummary{DownloadedFiles: 1},
			},
		}
	}

	for _, tc := range []struct {
		name   string
		mutate func(*JobResult)
		want   bool
	}{
		{"published with settlement fault", func(*JobResult) {}, true},
		{"published with settlement interruption", func(r *JobResult) {
			r.SettlementFailure = context.DeadlineExceeded
			r.SettlementFault = fault.Fault{}
			r.SettlementInterruption = TransferInterruptionDeadline
		}, true},
		{"no settlement error", func(r *JobResult) {
			r.SettlementFailure = nil
			r.SettlementFault = fault.Fault{}
		}, false},
		{"non-paused outcome", func(r *JobResult) {
			r.Outcome = DirectTreeOutcomeSuccess
		}, false},
		{"non-zero settlement kind", func(r *JobResult) {
			paused, err := NewDirectTreeSettlement(DirectTreeSettlementPaused)
			if err != nil {
				t.Fatal(err)
			}
			r.Settlement = paused
		}, false},
		{"selection failure reason present", func(r *JobResult) {
			r.SelectionFailureReason = SelectionFailureTargetMissing
		}, false},
		{"unpublished bytes remain", func(r *JobResult) {
			r.Progress.PublishedBytes--
		}, false},
		{"termination cause present", func(r *JobResult) {
			r.TerminationCause = errors.New("disconnected")
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result := base()
			tc.mutate(&result)
			if got := result.FailedPostPublicationSettlement(); got != tc.want {
				t.Fatalf("FailedPostPublicationSettlement() = %t, want %t (result=%+v)", got, tc.want, result)
			}
		})
	}
}

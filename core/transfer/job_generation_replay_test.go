package transfer

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/transfer/catalogwalk"
	"github.com/windshare/windshare/core/transfer/fault"
)

func snapshotRetainedBytes(snapshot catalog.DirectorySnapshot) uint64 {
	var total uint64
	for _, page := range snapshot.Pages() {
		total += page.EstimatedMemoryBytes()
	}
	return total
}

func TestTransferJobMultiPageGenerationReplaysFromBoundedCache(t *testing.T) {
	share := transferID[catalog.ShareInstance](0x71)
	root := transferID[catalog.DirectoryID](0x72)
	child := transferID[catalog.DirectoryID](0x73)
	rootFileA := transferID[catalog.FileID](0x74)
	rootFileB := transferID[catalog.FileID](0x75)
	childFileA := transferID[catalog.FileID](0x76)
	childFileB := transferID[catalog.FileID](0x77)

	rootSnapshot := multiPageJobSnapshot(
		t, share, root, 1,
		jobDirectoryEntry(t, child, "a-dir"),
		jobEntry(t, rootFileA, "m-file.bin", 1),
		jobEntry(t, rootFileB, "z-file.bin", 1),
	)
	childSnapshot := multiPageJobSnapshot(
		t, share, child, 2,
		jobEntry(t, childFileA, "c1.bin", 1),
		jobEntry(t, childFileB, "c2.bin", 1),
	)
	revisions := &jobRevisionClient{
		opened: make(map[catalog.FileID]OpenedRevision), failures: make(map[catalog.FileID]error),
	}
	for index, file := range []catalog.FileID{rootFileA, rootFileB, childFileA, childFileB} {
		descriptor := jobDescriptor(t, share, file, byte(10+index), 1)
		revisions.opened[file], _ = NewOpenedRevision(transferID[RevisionHandle](byte(20+index)), descriptor)
	}
	source := &countingJobCatalog{
		snapshots: map[catalog.DirectoryID]catalog.DirectorySnapshot{
			root:  rootSnapshot,
			child: childSnapshot,
		},
		loads: make(map[catalog.DirectoryID]int),
	}
	output := newJobOutput(share)
	rules, err := NewSelectionRules(true, nil)
	if err != nil {
		t.Fatal(err)
	}
	job, err := newTestTransferJob(t, testTransferJobConfig{
		ShareInstance: share, SyntheticRoot: root, Rules: rules,
		Catalog: source, Revisions: revisions, Blocks: scriptedRangeReader{}, Materializer: output,
	})
	if err != nil {
		t.Fatal(err)
	}

	result := job.Run(context.Background())
	if result.Outcome != DirectTreeOutcomeSuccess || result.SucceededFiles != 4 || result.TerminationCause != nil {
		t.Fatalf("result=%+v", result)
	}
	if source.loadCount(root) != 1 || source.loadCount(child) != 1 {
		t.Fatalf("multi-page catalog loads: root=%d child=%d, want 1 and 1",
			source.loadCount(root), source.loadCount(child))
	}
	// Parent files must still enqueue before lexically earlier subdirectories.
	wantOrder := []catalog.FileID{rootFileA, rootFileB, childFileA, childFileB}
	if !slices.Equal(revisions.order, wantOrder) {
		t.Fatalf("revision order=%v, want %v", revisions.order, wantOrder)
	}
	if !slices.Equal(output.finalized, []string{"windshare/a-dir", "windshare"}) {
		t.Fatalf("finalized=%v", output.finalized)
	}
}

func TestTransferJobStreamingReplaySkipsEmptyPhases(t *testing.T) {
	t.Run("files only", func(t *testing.T) {
		share := transferID[catalog.ShareInstance](0x81)
		root := transferID[catalog.DirectoryID](0x82)
		fileA := transferID[catalog.FileID](0x83)
		fileB := transferID[catalog.FileID](0x84)
		revisions := &jobRevisionClient{
			opened: map[catalog.FileID]OpenedRevision{
				fileA: mustTestRevision(t, share, fileA, 1, 1),
				fileB: mustTestRevision(t, share, fileB, 2, 1),
			},
			failures: make(map[catalog.FileID]error),
		}
		source := &countingJobCatalog{
			snapshots: map[catalog.DirectoryID]catalog.DirectorySnapshot{
				root: multiPageJobSnapshot(
					t, share, root, 1,
					jobEntry(t, fileA, "a.bin", 1),
					jobEntry(t, fileB, "b.bin", 1),
				),
			},
			loads: make(map[catalog.DirectoryID]int),
		}
		rules, _ := NewSelectionRules(true, nil)
		job, err := newTestTransferJob(t, testTransferJobConfig{
			ShareInstance: share, SyntheticRoot: root, Rules: rules,
			MultiPageReplayCacheBytes: new(uint64(0)),
			Catalog:                   source, Revisions: revisions, Blocks: scriptedRangeReader{}, Materializer: newJobOutput(share),
		})
		if err != nil {
			t.Fatal(err)
		}
		result := job.Run(context.Background())
		if result.Outcome != DirectTreeOutcomeSuccess || result.SucceededFiles != 2 {
			t.Fatalf("result=%+v", result)
		}
		// Terminal read + file replay only; directory replay is skipped.
		if got := source.loadCount(root); got != 2 {
			t.Fatalf("files-only streaming root opens=%d, want 2", got)
		}
	})

	t.Run("directories only", func(t *testing.T) {
		share := transferID[catalog.ShareInstance](0x85)
		root := transferID[catalog.DirectoryID](0x86)
		dirA := transferID[catalog.DirectoryID](0x87)
		dirB := transferID[catalog.DirectoryID](0x88)
		source := &countingJobCatalog{
			snapshots: map[catalog.DirectoryID]catalog.DirectorySnapshot{
				root: multiPageJobSnapshot(
					t, share, root, 1,
					jobDirectoryEntry(t, dirA, "a"),
					jobDirectoryEntry(t, dirB, "b"),
				),
				dirA: jobSnapshot(t, share, dirA, 2),
				dirB: jobSnapshot(t, share, dirB, 3),
			},
			loads: make(map[catalog.DirectoryID]int),
		}
		rules, _ := NewSelectionRules(true, nil)
		job, err := newTestTransferJob(t, testTransferJobConfig{
			ShareInstance: share, SyntheticRoot: root, Rules: rules,
			MultiPageReplayCacheBytes: new(uint64(0)),
			Catalog:                   source, Revisions: &jobRevisionClient{}, Blocks: scriptedRangeReader{}, Materializer: newJobOutput(share),
		})
		if err != nil {
			t.Fatal(err)
		}
		result := job.Run(context.Background())
		if result.Outcome != DirectTreeOutcomeSuccess {
			t.Fatalf("result=%+v", result)
		}
		// Terminal read + directory replay only; empty children open once each.
		if source.loadCount(root) != 2 || source.loadCount(dirA) != 1 || source.loadCount(dirB) != 1 {
			t.Fatalf("opens root=%d dirA=%d dirB=%d, want 2/1/1",
				source.loadCount(root), source.loadCount(dirA), source.loadCount(dirB))
		}
	})

	t.Run("no selected files or subdirectories", func(t *testing.T) {
		share := transferID[catalog.ShareInstance](0x89)
		root := transferID[catalog.DirectoryID](0x8a)
		source := &countingJobCatalog{
			snapshots: map[catalog.DirectoryID]catalog.DirectorySnapshot{
				root: multiPageJobSnapshot(
					t, share, root, 1,
					jobEntry(t, transferID[catalog.FileID](0x8b), "a.bin", 1),
					jobEntry(t, transferID[catalog.FileID](0x8c), "b.bin", 1),
				),
			},
			loads: make(map[catalog.DirectoryID]int),
		}
		rules, _ := NewSelectionRules(false, nil)
		job, err := newTestTransferJob(t, testTransferJobConfig{
			ShareInstance: share, SyntheticRoot: root, Rules: rules,
			MultiPageReplayCacheBytes: new(uint64(0)),
			Catalog:                   source, Revisions: &jobRevisionClient{}, Blocks: scriptedRangeReader{}, Materializer: newJobOutput(share),
		})
		if err != nil {
			t.Fatal(err)
		}
		result := job.Run(context.Background())
		if result.Outcome != DirectTreeOutcomeSuccess {
			t.Fatalf("result=%+v", result)
		}
		if got := source.loadCount(root); got != 1 {
			t.Fatalf("empty-selection streaming root opens=%d, want 1", got)
		}
	})

	t.Run("opaque probe leaf skips directory replay", func(t *testing.T) {
		share := transferID[catalog.ShareInstance](0x8d)
		root := transferID[catalog.DirectoryID](0x8e)
		leaf := transferID[catalog.DirectoryID](0x8f)
		target := transferID[catalog.FileID](0x90)
		source := &countingJobCatalog{
			snapshots: map[catalog.DirectoryID]catalog.DirectorySnapshot{
				root: jobSnapshot(t, share, root, 1, jobDirectoryEntry(t, leaf, "leaf")),
				leaf: multiPageJobSnapshot(
					t, share, leaf, 2,
					jobEntry(t, transferID[catalog.FileID](0x91), "a.bin", 1),
					jobEntry(t, transferID[catalog.FileID](0x92), "b.bin", 1),
				),
			},
			loads: make(map[catalog.DirectoryID]int),
		}
		rules, err := NewSelectionRules(false, []SelectionOverride{{FileID: target, Selected: true}})
		if err != nil {
			t.Fatal(err)
		}
		job, err := newTestTransferJob(t, testTransferJobConfig{
			ShareInstance: share, SyntheticRoot: root, Rules: rules,
			MultiPageReplayCacheBytes: new(uint64(0)),
			Catalog:                   source, Revisions: &jobRevisionClient{}, Blocks: scriptedRangeReader{}, Materializer: newJobOutput(share),
		})
		if err != nil {
			t.Fatal(err)
		}
		result := job.Run(context.Background())
		if result.Outcome != DirectTreeOutcomePartial || result.SelectionFailureReason != SelectionFailureTargetMissing ||
			!errors.Is(result.SelectionResolutionFailure, ErrSelectionTargetMissing) {
			t.Fatalf("result=%+v", result)
		}
		// Leaf has no subdirectories; opaque probe must not reopen it to scan for children.
		if got := source.loadCount(leaf); got != 1 {
			t.Fatalf("opaque probe leaf opens=%d, want 1", got)
		}
	})

	t.Run("opaque probe matched in directory skips directory replay", func(t *testing.T) {
		share := transferID[catalog.ShareInstance](0x93)
		root := transferID[catalog.DirectoryID](0x94)
		unrelatedDir := transferID[catalog.DirectoryID](0x95)
		target := transferID[catalog.FileID](0x96)
		revisions := &jobRevisionClient{
			opened: map[catalog.FileID]OpenedRevision{
				target: mustTestRevision(t, share, target, 1, 1),
			},
			failures: make(map[catalog.FileID]error),
		}
		source := &countingJobCatalog{
			snapshots: map[catalog.DirectoryID]catalog.DirectorySnapshot{
				root: multiPageJobSnapshot(
					t, share, root, 1,
					jobEntry(t, target, "target.bin", 1),
					jobDirectoryEntry(t, unrelatedDir, "z-unrelated"),
				),
				unrelatedDir: jobSnapshot(t, share, unrelatedDir, 2),
			},
			loads: make(map[catalog.DirectoryID]int),
		}
		rules, err := NewSelectionRules(false, []SelectionOverride{{FileID: target, Selected: true}})
		if err != nil {
			t.Fatal(err)
		}
		job, err := newTestTransferJob(t, testTransferJobConfig{
			ShareInstance: share, SyntheticRoot: root, Rules: rules,
			MultiPageReplayCacheBytes: new(uint64(0)),
			Catalog:                   source, Revisions: revisions, Blocks: scriptedRangeReader{}, Materializer: newJobOutput(share),
		})
		if err != nil {
			t.Fatal(err)
		}
		result := job.Run(context.Background())
		if result.Outcome != DirectTreeOutcomeSuccess || result.SucceededFiles != 1 {
			t.Fatalf("result=%+v", result)
		}
		// Probe matches target during terminal read and skips directory replay (1 open);
		// materialization performs terminal read + file replay only (2 opens, 3 total).
		if source.loadCount(root) != 3 || source.loadCount(unrelatedDir) != 0 {
			t.Fatalf("matched opaque streaming opens: root=%d unrelated=%d, want 3 and 0",
				source.loadCount(root), source.loadCount(unrelatedDir))
		}
	})
}

func TestTransferJobSharedActiveStackReplayCacheBudget(t *testing.T) {
	share := transferID[catalog.ShareInstance](0xa1)
	root := transferID[catalog.DirectoryID](0xa2)
	first := transferID[catalog.DirectoryID](0xa3)
	second := transferID[catalog.DirectoryID](0xa4)
	fileA1 := transferID[catalog.FileID](0xa5)
	fileA2 := transferID[catalog.FileID](0xa6)
	fileB1 := transferID[catalog.FileID](0xa7)
	fileB2 := transferID[catalog.FileID](0xa8)

	rootSnapshot := multiPageJobSnapshot(
		t, share, root, 1,
		jobDirectoryEntry(t, first, "first-branch"),
		jobDirectoryEntry(t, second, "second-branch"),
	)
	firstSnapshot := multiPageJobSnapshot(
		t, share, first, 2,
		jobEntry(t, fileA1, "a1.bin", 1),
		jobEntry(t, fileA2, "a2.bin", 1),
	)
	secondSnapshot := multiPageJobSnapshot(
		t, share, second, 3,
		jobEntry(t, fileB1, "b1.bin", 1),
		jobEntry(t, fileB2, "b2.bin", 1),
	)

	// Root caches cleanly during its terminal walk, then compacts Phase 2 down
	// to unvisited directory entries. While descending into first-branch, root
	// holds only second-branch, which leaves one byte too little for first-branch
	// so first-branch falls back to streaming; popping second-branch frees the
	// remaining entry budget so second-branch stays cached.
	secondEntryBytes := retainedChildDirectoryMemoryBytes(retainedChildDirectory{name: "second-branch"})
	budget := secondEntryBytes + snapshotRetainedBytes(firstSnapshot) - 1
	if budget < snapshotRetainedBytes(rootSnapshot) {
		t.Fatalf("fixture budget=%d cannot cache root=%d", budget, snapshotRetainedBytes(rootSnapshot))
	}
	revisions := &jobRevisionClient{
		opened: map[catalog.FileID]OpenedRevision{
			fileA1: mustTestRevision(t, share, fileA1, 1, 1),
			fileA2: mustTestRevision(t, share, fileA2, 2, 1),
			fileB1: mustTestRevision(t, share, fileB1, 3, 1),
			fileB2: mustTestRevision(t, share, fileB2, 4, 1),
		},
		failures: make(map[catalog.FileID]error),
	}
	source := &countingJobCatalog{
		snapshots: map[catalog.DirectoryID]catalog.DirectorySnapshot{
			root:   rootSnapshot,
			first:  firstSnapshot,
			second: secondSnapshot,
		},
		loads: make(map[catalog.DirectoryID]int),
	}
	rules, _ := NewSelectionRules(true, nil)
	job, err := newTestTransferJob(t, testTransferJobConfig{
		ShareInstance: share, SyntheticRoot: root, Rules: rules,
		MultiPageReplayCacheBytes: new(budget),
		Catalog:                   source, Revisions: revisions, Blocks: scriptedRangeReader{}, Materializer: newJobOutput(share),
	})
	if err != nil {
		t.Fatal(err)
	}

	result := job.Run(context.Background())
	if result.Outcome != DirectTreeOutcomeSuccess || result.SucceededFiles != 4 {
		t.Fatalf("result=%+v", result)
	}
	if source.loadCount(root) != 1 || source.loadCount(first) != 2 || source.loadCount(second) != 1 {
		t.Fatalf("shared-stack loads root=%d first=%d second=%d, want 1/2/1",
			source.loadCount(root), source.loadCount(first), source.loadCount(second))
	}
}

func TestTransferJobReleasesReplayCacheBudgetOnIsolatedAdmissionFailure(t *testing.T) {
	share := transferID[catalog.ShareInstance](0xb1)
	root := transferID[catalog.DirectoryID](0xb2)
	failedDir := transferID[catalog.DirectoryID](0xb3)
	healthyDir := transferID[catalog.DirectoryID](0xb4)
	fileA := transferID[catalog.FileID](0xb5)
	fileB := transferID[catalog.FileID](0xb6)

	rootSnapshot := jobSnapshot(
		t, share, root, 1,
		jobDirectoryEntry(t, failedDir, "a-denied"),
		jobDirectoryEntry(t, healthyDir, "b-healthy"),
	)
	failedSnapshot := multiPageJobSnapshot(
		t, share, failedDir, 2,
		jobEntry(t, transferID[catalog.FileID](0xb7), "d1.bin", 1),
		jobEntry(t, transferID[catalog.FileID](0xb8), "d2.bin", 1),
	)
	healthySnapshot := multiPageJobSnapshot(
		t, share, healthyDir, 3,
		jobEntry(t, fileA, "h1.bin", 1),
		jobEntry(t, fileB, "h2.bin", 1),
	)
	// Budget fits exactly one multi-page child at a time (single-page root does
	// not debit the multi-page stack budget). If a-denied leaked its retained
	// pages on admission failure, b-healthy would fall back to 2 opens.
	budget := max(snapshotRetainedBytes(failedSnapshot), snapshotRetainedBytes(healthySnapshot))
	output := newJobOutput(share)
	output.directoryAdmission = func(
		directory AuthenticatedSourceDirectory,
		admission DirectoryAdmission,
	) (DirectoryAdmission, error) {
		if directory.DirectoryID == failedDir {
			return DirectoryAdmission{}, outputFailure(fault.ScopeDirectoryLocal, fault.OutputStateIO, errors.New("mkdir denied"))
		}
		return admission, nil
	}
	revisions := &jobRevisionClient{
		opened: map[catalog.FileID]OpenedRevision{
			fileA: mustTestRevision(t, share, fileA, 1, 1),
			fileB: mustTestRevision(t, share, fileB, 2, 1),
		},
		failures: make(map[catalog.FileID]error),
	}
	source := &countingJobCatalog{
		snapshots: map[catalog.DirectoryID]catalog.DirectorySnapshot{
			root:       rootSnapshot,
			failedDir:  failedSnapshot,
			healthyDir: healthySnapshot,
		},
		loads: make(map[catalog.DirectoryID]int),
	}
	rules, _ := NewSelectionRules(true, nil)
	job, err := newTestTransferJob(t, testTransferJobConfig{
		ShareInstance: share, SyntheticRoot: root, Rules: rules,
		MultiPageReplayCacheBytes: new(budget),
		Catalog:                   source, Revisions: revisions, Blocks: scriptedRangeReader{}, Materializer: output,
	})
	if err != nil {
		t.Fatal(err)
	}

	result := job.Run(context.Background())
	if result.Outcome != DirectTreeOutcomePartial || result.SucceededFiles != 2 || len(result.Directories) != 1 {
		t.Fatalf("result=%+v", result)
	}
	if source.loadCount(failedDir) != 1 || source.loadCount(healthyDir) != 1 {
		t.Fatalf("loads after admission failure: failed=%d healthy=%d, want 1 and 1",
			source.loadCount(failedDir), source.loadCount(healthyDir))
	}
}

func TestTransferJobSinglePageDescendantsNeverStarveUnderMultiPageBudget(t *testing.T) {
	share := transferID[catalog.ShareInstance](0xc1)
	root := transferID[catalog.DirectoryID](0xc2)
	earlyDir := transferID[catalog.DirectoryID](0xc3)
	nestedDir := transferID[catalog.DirectoryID](0xc4)
	lateDir := transferID[catalog.DirectoryID](0xc5)
	earlyFile := transferID[catalog.FileID](0xc6)
	nestedFile := transferID[catalog.FileID](0xc7)
	lateFile := transferID[catalog.FileID](0xc8)

	// Root holds two multi-page directory pages so both stay live while
	// descending into a-dir on page 0. Setting budget to root's exact size
	// leaves 0 bytes in the shared multi-page budget throughout a-dir's subtree.
	rootSnapshot := multiPageJobSnapshot(
		t, share, root, 1,
		jobDirectoryEntry(t, earlyDir, "a-dir"),
		jobDirectoryEntry(t, lateDir, "z-dir"),
	)
	earlySnapshot := jobSnapshot(
		t, share, earlyDir, 2,
		jobEntry(t, earlyFile, "early.bin", 1),
		jobDirectoryEntry(t, nestedDir, "nested"),
	)
	nestedSnapshot := jobSnapshot(
		t, share, nestedDir, 3,
		jobEntry(t, nestedFile, "nested.bin", 1),
	)
	lateSnapshot := jobSnapshot(
		t, share, lateDir, 4,
		jobEntry(t, lateFile, "late.bin", 1),
	)
	revisions := &jobRevisionClient{
		opened: map[catalog.FileID]OpenedRevision{
			earlyFile:  mustTestRevision(t, share, earlyFile, 1, 1),
			nestedFile: mustTestRevision(t, share, nestedFile, 2, 1),
			lateFile:   mustTestRevision(t, share, lateFile, 3, 1),
		},
		failures: make(map[catalog.FileID]error),
	}
	source := &countingJobCatalog{
		snapshots: map[catalog.DirectoryID]catalog.DirectorySnapshot{
			root:      rootSnapshot,
			earlyDir:  earlySnapshot,
			nestedDir: nestedSnapshot,
			lateDir:   lateSnapshot,
		},
		loads: make(map[catalog.DirectoryID]int),
	}
	rules, _ := NewSelectionRules(true, nil)
	budget := snapshotRetainedBytes(rootSnapshot)
	job, err := newTestTransferJob(t, testTransferJobConfig{
		ShareInstance: share, SyntheticRoot: root, Rules: rules,
		MultiPageReplayCacheBytes: new(budget),
		Catalog:                   source, Revisions: revisions, Blocks: scriptedRangeReader{}, Materializer: newJobOutput(share),
	})
	if err != nil {
		t.Fatal(err)
	}

	result := job.Run(context.Background())
	if result.Outcome != DirectTreeOutcomeSuccess || result.SucceededFiles != 3 {
		t.Fatalf("result=%+v", result)
	}
	if source.loadCount(root) != 1 || source.loadCount(earlyDir) != 1 ||
		source.loadCount(nestedDir) != 1 || source.loadCount(lateDir) != 1 {
		t.Fatalf("loads with saturated multi-page budget: root=%d early=%d nested=%d late=%d, want 1/1/1/1",
			source.loadCount(root), source.loadCount(earlyDir), source.loadCount(nestedDir), source.loadCount(lateDir))
	}

	// Even with a strictly zero multi-page budget (root falls back to streaming),
	// every single-page descendant must still reuse its authenticated page.
	zeroBudgetSource := &countingJobCatalog{
		snapshots: source.snapshots,
		loads:     make(map[catalog.DirectoryID]int),
	}
	zeroJob, err := newTestTransferJob(t, testTransferJobConfig{
		ShareInstance: share, SyntheticRoot: root, Rules: rules,
		MultiPageReplayCacheBytes: new(uint64(0)),
		Catalog:                   zeroBudgetSource, Revisions: revisions, Blocks: scriptedRangeReader{}, Materializer: newJobOutput(share),
	})
	if err != nil {
		t.Fatal(err)
	}
	zeroResult := zeroJob.Run(context.Background())
	if zeroResult.Outcome != DirectTreeOutcomeSuccess || zeroResult.SucceededFiles != 3 {
		t.Fatalf("zero-budget result=%+v", zeroResult)
	}
	if zeroBudgetSource.loadCount(root) != 2 || zeroBudgetSource.loadCount(earlyDir) != 1 ||
		zeroBudgetSource.loadCount(nestedDir) != 1 || zeroBudgetSource.loadCount(lateDir) != 1 {
		t.Fatalf("loads with zero multi-page budget: root=%d early=%d nested=%d late=%d, want 2/1/1/1",
			zeroBudgetSource.loadCount(root), zeroBudgetSource.loadCount(earlyDir),
			zeroBudgetSource.loadCount(nestedDir), zeroBudgetSource.loadCount(lateDir))
	}
}

func TestTransferJobReclaimsFileOnlyPagesBeforeDirectoryReplay(t *testing.T) {
	share := transferID[catalog.ShareInstance](0xd1)
	root := transferID[catalog.DirectoryID](0xd2)
	earlyDir := transferID[catalog.DirectoryID](0xd3)
	rootFileA := transferID[catalog.FileID](0xd4)
	rootFileB := transferID[catalog.FileID](0xd5)
	childFileA := transferID[catalog.FileID](0xd6)
	childFileB := transferID[catalog.FileID](0xd7)

	// Page 0 of root holds a-dir; pages 1 and 2 hold only files. Reclaiming
	// pages 1 and 2 before directory replay frees enough active-stack budget for
	// multi-page a-dir to stay cached even though root+a-dir exceeds budget.
	rootSnapshot := multiPageJobSnapshot(
		t, share, root, 1,
		jobDirectoryEntry(t, earlyDir, "a-dir"),
		jobEntry(t, rootFileA, "m-file.bin", 1),
		jobEntry(t, rootFileB, "z-file.bin", 1),
	)
	childSnapshot := multiPageJobSnapshot(
		t, share, earlyDir, 2,
		jobEntry(t, childFileA, "c1.bin", 1),
		jobEntry(t, childFileB, "c2.bin", 1),
	)
	rootPages := rootSnapshot.Pages()
	budget := max(snapshotRetainedBytes(rootSnapshot), rootPages[0].EstimatedMemoryBytes()+snapshotRetainedBytes(childSnapshot))
	if budget >= snapshotRetainedBytes(rootSnapshot)+snapshotRetainedBytes(childSnapshot) {
		t.Fatalf("test fixture did not require reclaiming file-only pages: budget=%d root=%d child=%d",
			budget, snapshotRetainedBytes(rootSnapshot), snapshotRetainedBytes(childSnapshot))
	}
	revisions := &jobRevisionClient{
		opened: map[catalog.FileID]OpenedRevision{
			rootFileA:  mustTestRevision(t, share, rootFileA, 1, 1),
			rootFileB:  mustTestRevision(t, share, rootFileB, 2, 1),
			childFileA: mustTestRevision(t, share, childFileA, 3, 1),
			childFileB: mustTestRevision(t, share, childFileB, 4, 1),
		},
		failures: make(map[catalog.FileID]error),
	}
	source := &countingJobCatalog{
		snapshots: map[catalog.DirectoryID]catalog.DirectorySnapshot{
			root:     rootSnapshot,
			earlyDir: childSnapshot,
		},
		loads: make(map[catalog.DirectoryID]int),
	}
	rules, _ := NewSelectionRules(true, nil)
	job, err := newTestTransferJob(t, testTransferJobConfig{
		ShareInstance: share, SyntheticRoot: root, Rules: rules,
		MultiPageReplayCacheBytes: new(budget),
		Catalog:                   source, Revisions: revisions, Blocks: scriptedRangeReader{}, Materializer: newJobOutput(share),
	})
	if err != nil {
		t.Fatal(err)
	}

	result := job.Run(context.Background())
	if result.Outcome != DirectTreeOutcomeSuccess || result.SucceededFiles != 4 {
		t.Fatalf("result=%+v", result)
	}
	if source.loadCount(root) != 1 || source.loadCount(earlyDir) != 1 {
		t.Fatalf("loads after reclaiming file-only pages: root=%d a-dir=%d, want 1 and 1",
			source.loadCount(root), source.loadCount(earlyDir))
	}
	wantOrder := []catalog.FileID{rootFileA, rootFileB, childFileA, childFileB}
	if !slices.Equal(revisions.order, wantOrder) {
		t.Fatalf("revision order=%v, want %v", revisions.order, wantOrder)
	}
}

func TestIncrementalDirectoryDiscoveryRetainedPageAdoption(t *testing.T) {
	share := transferID[catalog.ShareInstance](0xe1)
	root := transferID[catalog.DirectoryID](0xe2)
	childDir := transferID[catalog.DirectoryID](0xe3)
	fileA := transferID[catalog.FileID](0xe4)
	fileB := transferID[catalog.FileID](0xe5)
	unmatchedTarget := transferID[catalog.FileID](0xe6)

	multiFiles := multiPageJobSnapshot(
		t, share, root, 1,
		jobEntry(t, fileA, "a.bin", 1),
		jobEntry(t, fileB, "b.bin", 1),
	)
	multiMixed := multiPageJobSnapshot(
		t, share, root, 2,
		jobEntry(t, fileA, "a.bin", 1),
		jobDirectoryEntry(t, childDir, "sub"),
	)
	singleFile := jobSnapshot(t, share, root, 3, jobEntry(t, fileA, "a.bin", 1))

	cases := []struct {
		name            string
		snapshot        catalog.DirectorySnapshot
		rules           func(t *testing.T) SelectionRules
		request         incrementalDirectoryRequest
		wantPages       int
		wantDebited     uint64
		wantNeedsReplay bool
	}{
		{
			name:     "standard without replay phases skips adoption",
			snapshot: multiFiles,
			rules: func(t *testing.T) SelectionRules {
				rules, err := NewSelectionRules(false, nil)
				if err != nil {
					t.Fatal(err)
				}
				return rules
			},
			request:     incrementalDirectoryRequest{directory: root, selected: false, mode: incrementalDiscoveryStandard},
			wantPages:   0,
			wantDebited: 0,
		},
		{
			name:     "opaque probe leaf skips adoption",
			snapshot: multiFiles,
			rules: func(t *testing.T) SelectionRules {
				rules, err := NewSelectionRules(false, []SelectionOverride{{FileID: unmatchedTarget, Selected: true}})
				if err != nil {
					t.Fatal(err)
				}
				return rules
			},
			request:     incrementalDirectoryRequest{directory: root, selected: false, mode: incrementalDiscoveryOpaqueProbe},
			wantPages:   0,
			wantDebited: 0,
		},
		{
			name:     "opaque probe with all targets matched skips adoption",
			snapshot: multiMixed,
			rules: func(t *testing.T) SelectionRules {
				rules, err := NewSelectionRules(false, []SelectionOverride{{FileID: fileA, Selected: true}})
				if err != nil {
					t.Fatal(err)
				}
				return rules
			},
			request:     incrementalDirectoryRequest{directory: root, selected: false, mode: incrementalDiscoveryOpaqueProbe},
			wantPages:   0,
			wantDebited: 0,
		},
		{
			name:     "multi-page with replay debits shared cache budget",
			snapshot: multiFiles,
			rules: func(t *testing.T) SelectionRules {
				rules, err := NewSelectionRules(true, nil)
				if err != nil {
					t.Fatal(err)
				}
				return rules
			},
			request:         incrementalDirectoryRequest{directory: root, selected: true, mode: incrementalDiscoveryStandard},
			wantPages:       len(multiFiles.Pages()),
			wantDebited:     snapshotRetainedBytes(multiFiles),
			wantNeedsReplay: true,
		},
		{
			name:     "single-page with replay retains page without debiting budget",
			snapshot: singleFile,
			rules: func(t *testing.T) SelectionRules {
				rules, err := NewSelectionRules(true, nil)
				if err != nil {
					t.Fatal(err)
				}
				return rules
			},
			request:         incrementalDirectoryRequest{directory: root, selected: true, mode: incrementalDiscoveryStandard},
			wantPages:       1,
			wantDebited:     0,
			wantNeedsReplay: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			source := &countingJobCatalog{
				snapshots: map[catalog.DirectoryID]catalog.DirectorySnapshot{root: tc.snapshot},
				loads:     make(map[catalog.DirectoryID]int),
			}
			budget := snapshotRetainedBytes(tc.snapshot) + 1024
			job, err := newTestTransferJob(t, testTransferJobConfig{
				ShareInstance:             share,
				SyntheticRoot:             root,
				Rules:                     tc.rules(t),
				MultiPageReplayCacheBytes: new(budget),
				Catalog:                   source,
				Revisions:                 &jobRevisionClient{},
				Blocks:                    scriptedRangeReader{},
				Materializer:              newJobOutput(share),
			})
			if err != nil {
				t.Fatal(err)
			}
			run, err := newJobRun(job, context.Background())
			if err != nil {
				t.Fatal(err)
			}
			cursor, err := source.OpenDirectoryPages(context.Background(), root, catalog.PageReadContinuous)
			if err != nil {
				t.Fatal(err)
			}
			meter, ok := catalogwalk.NewMeter(job.catalogWalkLimits)
			if !ok {
				t.Fatal("NewMeter failed")
			}
			discovery := incrementalDirectoryDiscovery{
				run:        run,
				request:    tc.request,
				checkpoint: run.checkpointClaims(),
				selection:  newDiscoveredSelection(),
			}
			usable, readErr := discovery.readTerminalGeneration(context.Background(), cursor, meter)
			if readErr != nil || !usable {
				t.Fatalf("readTerminalGeneration() = (%v, %v), want (true, nil)", usable, readErr)
			}
			if discovery.needsReplay() != tc.wantNeedsReplay {
				t.Fatalf("needsReplay() = %v, want %v", discovery.needsReplay(), tc.wantNeedsReplay)
			}
			if len(discovery.retainedPages) != tc.wantPages {
				t.Fatalf("len(retainedPages) = %d, want %d", len(discovery.retainedPages), tc.wantPages)
			}
			if discovery.debitedReplayCacheBytes != tc.wantDebited {
				t.Fatalf("debitedReplayCacheBytes = %d, want %d", discovery.debitedReplayCacheBytes, tc.wantDebited)
			}
			if wantRemaining := budget - tc.wantDebited; run.replayCacheRemaining != wantRemaining {
				t.Fatalf("replayCacheRemaining = %d, want %d", run.replayCacheRemaining, wantRemaining)
			}
			discovery.releaseRetainedPages()
			if discovery.debitedReplayCacheBytes != 0 || run.replayCacheRemaining != budget {
				t.Fatalf("after release: debited=%d remaining=%d, want 0 and %d",
					discovery.debitedReplayCacheBytes, run.replayCacheRemaining, budget)
			}
		})
	}
}

func mustTestRevision(
	t *testing.T,
	share catalog.ShareInstance,
	file catalog.FileID,
	seed byte,
	size uint64,
) OpenedRevision {
	t.Helper()
	descriptor := jobDescriptor(t, share, file, seed, size)
	opened, err := NewOpenedRevision(transferID[RevisionHandle](seed+0x40), descriptor)
	if err != nil {
		t.Fatal(err)
	}
	return opened
}

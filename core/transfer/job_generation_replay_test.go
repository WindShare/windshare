package transfer

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/windshare/windshare/core/catalog"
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
			ReplayCacheBytes: new(uint64(0)),
			Catalog:          source, Revisions: revisions, Blocks: scriptedRangeReader{}, Materializer: newJobOutput(share),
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
			ReplayCacheBytes: new(uint64(0)),
			Catalog:          source, Revisions: &jobRevisionClient{}, Blocks: scriptedRangeReader{}, Materializer: newJobOutput(share),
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
			ReplayCacheBytes: new(uint64(0)),
			Catalog:          source, Revisions: &jobRevisionClient{}, Blocks: scriptedRangeReader{}, Materializer: newJobOutput(share),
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
			ReplayCacheBytes: new(uint64(0)),
			Catalog:          source, Revisions: &jobRevisionClient{}, Blocks: scriptedRangeReader{}, Materializer: newJobOutput(share),
		})
		if err != nil {
			t.Fatal(err)
		}
		result := job.Run(context.Background())
		if result.Outcome != DirectTreeOutcomePartial || !errors.Is(result.SelectionResolutionFailure, ErrSelectionTargetMissing) {
			t.Fatalf("result=%+v", result)
		}
		// Leaf has no subdirectories; opaque probe must not reopen it to scan for children.
		if got := source.loadCount(leaf); got != 1 {
			t.Fatalf("opaque probe leaf opens=%d, want 1", got)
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

	// Fit root plus one byte less than first-branch so descending into page 0
	// of root forces first-branch onto streaming fallback, then finishing root
	// page 0 releases enough active-stack budget for second-branch to stay cached.
	budget := snapshotRetainedBytes(rootSnapshot) + snapshotRetainedBytes(firstSnapshot) - 1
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
		ReplayCacheBytes: new(budget),
		Catalog:          source, Revisions: revisions, Blocks: scriptedRangeReader{}, Materializer: newJobOutput(share),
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
	// Budget fits root plus one multi-page child at a time. If a-denied leaked
	// its retained pages on admission failure, b-healthy would fall back to 2 opens.
	budget := snapshotRetainedBytes(rootSnapshot) + max(snapshotRetainedBytes(failedSnapshot), snapshotRetainedBytes(healthySnapshot))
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
		ReplayCacheBytes: new(budget),
		Catalog:          source, Revisions: revisions, Blocks: scriptedRangeReader{}, Materializer: output,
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

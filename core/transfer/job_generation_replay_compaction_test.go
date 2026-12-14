package transfer

import (
	"context"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/windshare/windshare/core/catalog"
)

func pagedJobSnapshot(
	t *testing.T,
	share catalog.ShareInstance,
	directory catalog.DirectoryID,
	generation byte,
	pageEntries ...[]catalog.Entry,
) catalog.DirectorySnapshot {
	t.Helper()
	pages := make([]catalog.CatalogPage, 0, len(pageEntries))
	var previous catalog.PageCommitment
	for index, entries := range pageEntries {
		page, _, err := catalog.NewCatalogPage(catalog.CatalogPageSpec{
			ShareInstance: share,
			DirectoryID:   directory,
			Generation:    transferID[catalog.DirectoryGeneration](generation),
			PageIndex:     uint32(index),
			PageCount:     uint32(len(pageEntries)),
			Previous:      previous,
			Entries:       entries,
		})
		if err != nil {
			t.Fatal(err)
		}
		pages = append(pages, page)
		previous = page.Commitment()
	}
	snapshot, err := catalog.NewDirectorySnapshot(pages)
	if err != nil {
		t.Fatal(err)
	}
	return snapshot
}

func TestPendingChildDirectoriesBoundStorageWhileReturningEachDebit(t *testing.T) {
	share := transferID[catalog.ShareInstance](0x71)
	root := transferID[catalog.DirectoryID](0x72)
	names := []string{"a", "bb", "ccc", "d", "ee", "fff", "g", "hh", "iii"}
	var entries []catalog.Entry
	var wantDebit uint64
	for i, name := range names {
		entries = append(entries, jobDirectoryEntry(t, transferID[catalog.DirectoryID](byte(i+1)), name))
		wantDebit += retainedChildDirectoryMemoryBytes(retainedChildDirectory{name: name})
	}
	snapshot := pagedJobSnapshot(t, share, root, 1, entries[:4], entries[4:])
	budget := snapshotRetainedBytes(snapshot)
	rules, err := NewSelectionRules(true, nil)
	if err != nil {
		t.Fatal(err)
	}
	discovery := incrementalDirectoryDiscovery{
		run:                     &jobRun{job: &TransferJob{rules: rules}},
		request:                 incrementalDirectoryRequest{directory: root, selected: true},
		retainedPages:           snapshot.Pages(),
		debitedReplayCacheBytes: budget,
	}
	pending := discovery.compactRetainedDirectories()
	if pending.remaining() != len(names) {
		t.Fatalf("compacted %d children, want %d", pending.remaining(), len(names))
	}

	// Tracking the last slot detects reslicing or clipping, both of which can
	// lower the visible capacity without releasing the original allocation.
	last := &pending.entries[len(pending.entries)-1]
	slots := cap(pending.entries)
	for i, name := range names {
		child := pending.pop()
		if child.name != name {
			t.Fatalf("child %d = %q, want %q", i, child.name, name)
		}
		wantDebit -= retainedChildDirectoryMemoryBytes(child)
		if discovery.debitedReplayCacheBytes != wantDebit || discovery.run.replayCacheRemaining != budget-wantDebit {
			t.Fatalf("after %q: debited=%d remaining=%d, want %d and %d", name,
				discovery.debitedReplayCacheBytes, discovery.run.replayCacheRemaining, wantDebit, budget-wantDebit)
		}
		remaining := len(names) - i - 1
		if pending.remaining() != remaining {
			t.Fatalf("after %q: %d pending, want %d", name, pending.remaining(), remaining)
		}
		if remaining == 0 {
			if pending.entries != nil {
				t.Fatal("last child still pins the directory array")
			}
			break
		}
		if nextLast := &pending.entries[len(pending.entries)-1]; nextLast != last {
			last, slots = nextLast, cap(pending.entries)
		}
		if slots > 2*remaining {
			t.Fatalf("after %q: holding %d slots for %d pending children", name, slots, remaining)
		}
	}
}

func TestTransferJobReclaimsMixedPageDeadFilesBeforeDirectoryReplay(t *testing.T) {
	share := transferID[catalog.ShareInstance](0xd8)
	root := transferID[catalog.DirectoryID](0xd9)
	earlyDir := transferID[catalog.DirectoryID](0xda)
	lateDir := transferID[catalog.DirectoryID](0xdb)
	rootFile1 := transferID[catalog.FileID](0xdc)
	rootFile2 := transferID[catalog.FileID](0xdd)
	rootFile3 := transferID[catalog.FileID](0xde)
	rootFile4 := transferID[catalog.FileID](0xdf)
	earlyFileA := transferID[catalog.FileID](0xe0)
	earlyFileB := transferID[catalog.FileID](0xe1)
	lateFileA := transferID[catalog.FileID](0xe2)
	lateFileB := transferID[catalog.FileID](0xe3)

	// Every page of root mixes dead files with one subdirectory, so page-level
	// reclamation could not free a single page. Phase 2 compaction must drop all
	// file entries and page overhead before descending into a-dir.
	rootSnapshot := pagedJobSnapshot(
		t, share, root, 1,
		[]catalog.Entry{
			jobDirectoryEntry(t, earlyDir, "a-dir"),
			jobEntry(t, rootFile1, "b-file-01.bin", 1),
			jobEntry(t, rootFile2, "c-file-02.bin", 1),
		},
		[]catalog.Entry{
			jobDirectoryEntry(t, lateDir, "m-dir"),
			jobEntry(t, rootFile3, "n-file-03.bin", 1),
			jobEntry(t, rootFile4, "z-file-04.bin", 1),
		},
	)
	earlySnapshot := multiPageJobSnapshot(
		t, share, earlyDir, 2,
		jobEntry(t, earlyFileA, "e1.bin", 1),
		jobEntry(t, earlyFileB, "e2.bin", 1),
	)
	lateSnapshot := multiPageJobSnapshot(
		t, share, lateDir, 3,
		jobEntry(t, lateFileA, "l1.bin", 1),
		jobEntry(t, lateFileB, "l2.bin", 1),
	)
	lateDirEntryBytes := retainedChildDirectoryMemoryBytes(retainedChildDirectory{name: "m-dir"})
	budget := max(
		snapshotRetainedBytes(rootSnapshot),
		lateDirEntryBytes+snapshotRetainedBytes(earlySnapshot),
	)
	if budget >= snapshotRetainedBytes(rootSnapshot)+snapshotRetainedBytes(earlySnapshot) {
		t.Fatalf("fixture did not require mixed-page compaction: budget=%d root=%d early=%d",
			budget, snapshotRetainedBytes(rootSnapshot), snapshotRetainedBytes(earlySnapshot))
	}
	revisions := &jobRevisionClient{
		opened: map[catalog.FileID]OpenedRevision{
			rootFile1:  mustTestRevision(t, share, rootFile1, 1, 1),
			rootFile2:  mustTestRevision(t, share, rootFile2, 2, 1),
			rootFile3:  mustTestRevision(t, share, rootFile3, 3, 1),
			rootFile4:  mustTestRevision(t, share, rootFile4, 4, 1),
			earlyFileA: mustTestRevision(t, share, earlyFileA, 5, 1),
			earlyFileB: mustTestRevision(t, share, earlyFileB, 6, 1),
			lateFileA:  mustTestRevision(t, share, lateFileA, 7, 1),
			lateFileB:  mustTestRevision(t, share, lateFileB, 8, 1),
		},
		failures: make(map[catalog.FileID]error),
	}
	source := &countingJobCatalog{
		snapshots: map[catalog.DirectoryID]catalog.DirectorySnapshot{
			root:     rootSnapshot,
			earlyDir: earlySnapshot,
			lateDir:  lateSnapshot,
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
	if result.Outcome != DirectTreeOutcomeSuccess || result.SucceededFiles != 8 {
		t.Fatalf("result=%+v", result)
	}
	if source.loadCount(root) != 1 || source.loadCount(earlyDir) != 1 || source.loadCount(lateDir) != 1 {
		t.Fatalf("mixed-page loads: root=%d a-dir=%d m-dir=%d, want 1/1/1",
			source.loadCount(root), source.loadCount(earlyDir), source.loadCount(lateDir))
	}
	wantOrder := []catalog.FileID{
		rootFile1, rootFile2, rootFile3, rootFile4,
		earlyFileA, earlyFileB, lateFileA, lateFileB,
	}
	if !slices.Equal(revisions.order, wantOrder) {
		t.Fatalf("revision order=%v, want %v", revisions.order, wantOrder)
	}
}

func TestTransferJobRetainedDirectoryCompactionHandlesOpaqueAndPathSelections(t *testing.T) {
	t.Run("path selection drops unselected siblings from compacted budget", func(t *testing.T) {
		share := transferID[catalog.ShareInstance](0xe4)
		root := transferID[catalog.DirectoryID](0xe5)
		skippedA := transferID[catalog.DirectoryID](0xe6)
		skippedB := transferID[catalog.DirectoryID](0xe7)
		targetDir := transferID[catalog.DirectoryID](0xe8)
		targetFileA := transferID[catalog.FileID](0xe9)
		targetFileB := transferID[catalog.FileID](0xea)

		rootSnapshot := pagedJobSnapshot(
			t, share, root, 1,
			[]catalog.Entry{
				jobDirectoryEntry(t, skippedA, "a-ignored-branch"),
				jobEntry(t, transferID[catalog.FileID](0xeb), "b-ignored.bin", 1),
			},
			[]catalog.Entry{
				jobDirectoryEntry(t, targetDir, "docs"),
				jobDirectoryEntry(t, skippedB, "z-ignored-branch"),
			},
		)
		targetSnapshot := multiPageJobSnapshot(
			t, share, targetDir, 2,
			jobEntry(t, targetFileA, "guide.md", 1),
			jobEntry(t, targetFileB, "notes.md", 1),
		)
		// Budget fits root and targetDir separately, requiring compaction to
		// release both dead files and unselected sibling directories before docs.
		budget := max(snapshotRetainedBytes(rootSnapshot), snapshotRetainedBytes(targetSnapshot))
		if budget >= snapshotRetainedBytes(rootSnapshot)+snapshotRetainedBytes(targetSnapshot) {
			t.Fatalf("fixture did not constrain budget: budget=%d root=%d target=%d",
				budget, snapshotRetainedBytes(rootSnapshot), snapshotRetainedBytes(targetSnapshot))
		}
		revisions := &jobRevisionClient{
			opened: map[catalog.FileID]OpenedRevision{
				targetFileA: mustTestRevision(t, share, targetFileA, 1, 1),
				targetFileB: mustTestRevision(t, share, targetFileB, 2, 1),
			},
			failures: make(map[catalog.FileID]error),
		}
		source := &countingJobCatalog{
			snapshots: map[catalog.DirectoryID]catalog.DirectorySnapshot{
				root:      rootSnapshot,
				targetDir: targetSnapshot,
			},
			loads: make(map[catalog.DirectoryID]int),
		}
		rules, err := NewPathSelectionRules([]string{"docs"})
		if err != nil {
			t.Fatal(err)
		}
		job, err := newTestTransferJob(t, testTransferJobConfig{
			ShareInstance: share, SyntheticRoot: root, Rules: rules,
			MultiPageReplayCacheBytes: new(budget),
			Catalog:                   source, Revisions: revisions, Blocks: scriptedRangeReader{}, Materializer: newJobOutput(share),
		})
		if err != nil {
			t.Fatal(err)
		}
		result := job.Run(context.Background())
		if result.Outcome != DirectTreeOutcomeSuccess || result.SucceededFiles != 2 {
			t.Fatalf("result=%+v", result)
		}
		if source.loadCount(root) != 1 || source.loadCount(targetDir) != 1 ||
			source.loadCount(skippedA) != 0 || source.loadCount(skippedB) != 0 {
			t.Fatalf("path-selection loads: root=%d docs=%d skippedA=%d skippedB=%d, want 1/1/0/0",
				source.loadCount(root), source.loadCount(targetDir),
				source.loadCount(skippedA), source.loadCount(skippedB))
		}
	})

	t.Run("opaque probe stops early and materializes only selected or proven branches", func(t *testing.T) {
		share := transferID[catalog.ShareInstance](0xec)
		root := transferID[catalog.DirectoryID](0xed)
		selectedDir := transferID[catalog.DirectoryID](0xee)
		provenDir := transferID[catalog.DirectoryID](0xef)
		unvisitedDir := transferID[catalog.DirectoryID](0xf0)
		selectedFile := transferID[catalog.FileID](0xf1)
		nestedTarget := transferID[catalog.FileID](0xf2)

		rootSnapshot := pagedJobSnapshot(
			t, share, root, 1,
			[]catalog.Entry{
				jobDirectoryEntry(t, selectedDir, "a-selected"),
				jobEntry(t, transferID[catalog.FileID](0xf3), "b-unselected.bin", 1),
			},
			[]catalog.Entry{
				jobDirectoryEntry(t, provenDir, "m-proven"),
				jobDirectoryEntry(t, unvisitedDir, "z-unvisited"),
			},
		)
		selectedSnapshot := multiPageJobSnapshot(
			t, share, selectedDir, 2,
			jobEntry(t, selectedFile, "s1.bin", 1),
			jobEntry(t, transferID[catalog.FileID](0xf4), "s2.bin", 1),
		)
		provenSnapshot := multiPageJobSnapshot(
			t, share, provenDir, 3,
			jobEntry(t, transferID[catalog.FileID](0xf5), "other.bin", 1),
			jobEntry(t, nestedTarget, "target.bin", 1),
		)
		revisions := &jobRevisionClient{
			opened: map[catalog.FileID]OpenedRevision{
				selectedFile:                     mustTestRevision(t, share, selectedFile, 1, 1),
				transferID[catalog.FileID](0xf4): mustTestRevision(t, share, transferID[catalog.FileID](0xf4), 2, 1),
				nestedTarget:                     mustTestRevision(t, share, nestedTarget, 3, 1),
			},
			failures: make(map[catalog.FileID]error),
		}
		source := &countingJobCatalog{
			snapshots: map[catalog.DirectoryID]catalog.DirectorySnapshot{
				root:        rootSnapshot,
				selectedDir: selectedSnapshot,
				provenDir:   provenSnapshot,
			},
			loads: make(map[catalog.DirectoryID]int),
		}
		rules, err := NewSelectionRules(false, []SelectionOverride{
			{DirectoryID: selectedDir, Selected: true},
			{FileID: nestedTarget, Selected: true},
		})
		if err != nil {
			t.Fatal(err)
		}
		// Setting budget to root's exact size proves early probe termination
		// before z-unvisited returns its debited bytes: any leak would force
		// root's subsequent materialization pass onto streaming (3 opens).
		unvisitedBytes := retainedChildDirectoryMemoryBytes(retainedChildDirectory{name: "z-unvisited"})
		budget := max(
			snapshotRetainedBytes(rootSnapshot),
			unvisitedBytes+snapshotRetainedBytes(provenSnapshot),
		)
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
		// Probe matches selectedDir on root without descending into it, descends
		// into m-proven to match target.bin, then stops before z-unvisited.
		// Materialization reopens root and m-proven once each, and opens a-selected once.
		if source.loadCount(root) != 2 || source.loadCount(selectedDir) != 1 ||
			source.loadCount(provenDir) != 2 || source.loadCount(unvisitedDir) != 0 {
			t.Fatalf("opaque loads: root=%d selected=%d proven=%d unvisited=%d, want 2/1/2/0",
				source.loadCount(root), source.loadCount(selectedDir),
				source.loadCount(provenDir), source.loadCount(unvisitedDir))
		}
	})
}

func TestPlanChildDirectoryMatchesEveryDiscoveryMode(t *testing.T) {
	share := transferID[catalog.ShareInstance](0xf6)
	root := transferID[catalog.DirectoryID](0xf7)
	dirA := transferID[catalog.DirectoryID](0xf8)
	dirB := transferID[catalog.DirectoryID](0xf9)
	targetFile := transferID[catalog.FileID](0xfa)
	evidence := opaqueSelectionEvidence{
		generation: transferID[catalog.DirectoryGeneration](0x11),
		terminal:   catalog.PageCommitment{0x22},
	}

	makeDiscovery := func(
		t *testing.T,
		rules SelectionRules,
		request incrementalDirectoryRequest,
		retainEvidence bool,
	) incrementalDirectoryDiscovery {
		t.Helper()
		job, err := newTestTransferJob(t, testTransferJobConfig{
			ShareInstance: share, SyntheticRoot: root, Rules: rules,
			Catalog: &countingJobCatalog{}, Revisions: &jobRevisionClient{},
			Blocks: scriptedRangeReader{}, Materializer: newJobOutput(share),
		})
		if err != nil {
			t.Fatal(err)
		}
		run, err := newJobRun(job, context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if retainEvidence {
			if err := run.retainOpaqueSelectionEvidence(dirA, evidence); err != nil {
				t.Fatal(err)
			}
		}
		return incrementalDirectoryDiscovery{run: run, request: request}
	}

	defaultAll, _ := NewSelectionRules(true, nil)
	defaultNone, _ := NewSelectionRules(false, nil)
	pathRules, _ := NewPathSelectionRules([]string{"docs/readme.md"})
	opaqueRules, _ := NewSelectionRules(false, []SelectionOverride{
		{DirectoryID: dirA, Selected: true},
		{FileID: targetFile, Selected: true},
	})
	opaqueFileOnly, _ := NewSelectionRules(false, []SelectionOverride{
		{FileID: targetFile, Selected: true},
	})

	cases := []struct {
		name           string
		rules          SelectionRules
		request        incrementalDirectoryRequest
		retainEvidence bool
		child          catalog.DirectoryID
		path           string
		want           childDirectoryDiscoveryPlan
	}{
		{
			name:    "standard selected directory",
			rules:   defaultAll,
			request: incrementalDirectoryRequest{directory: root, selected: true, mode: incrementalDiscoveryStandard},
			child:   dirA,
			path:    "sub",
			want:    childDirectoryDiscoveryPlan{kind: childDirectoryStandard, selected: true},
		},
		{
			name:    "standard unselected without descendants skips",
			rules:   defaultNone,
			request: incrementalDirectoryRequest{directory: root, selected: false, mode: incrementalDiscoveryStandard},
			child:   dirA,
			path:    "sub",
			want:    childDirectoryDiscoveryPlan{},
		},
		{
			name:    "standard path ancestor descends unselected",
			rules:   pathRules,
			request: incrementalDirectoryRequest{directory: root, selected: false, mode: incrementalDiscoveryStandard},
			child:   dirA,
			path:    "docs",
			want:    childDirectoryDiscoveryPlan{kind: childDirectoryStandard, selected: false},
		},
		{
			name:    "standard opaque search starts opaque branch for unselected child",
			rules:   opaqueRules,
			request: incrementalDirectoryRequest{directory: root, selected: false, mode: incrementalDiscoveryStandard},
			child:   dirB,
			path:    "other",
			want:    childDirectoryDiscoveryPlan{kind: childDirectoryOpaqueBranch},
		},
		{
			name:    "opaque probe skips directly selected child while marking selected",
			rules:   opaqueRules,
			request: incrementalDirectoryRequest{directory: root, selected: false, mode: incrementalDiscoveryOpaqueProbe},
			child:   dirA,
			path:    "selected",
			want:    childDirectoryDiscoveryPlan{kind: childDirectorySkip, selected: true},
		},
		{
			name:    "opaque probe descends unselected child",
			rules:   opaqueRules,
			request: incrementalDirectoryRequest{directory: root, selected: false, mode: incrementalDiscoveryOpaqueProbe},
			child:   dirB,
			path:    "other",
			want:    childDirectoryDiscoveryPlan{kind: childDirectoryOpaqueProbe},
		},
		{
			name:    "opaque materialization switches selected child to standard",
			rules:   opaqueRules,
			request: incrementalDirectoryRequest{directory: root, selected: false, mode: incrementalDiscoveryOpaqueMaterialization},
			child:   dirA,
			path:    "selected",
			want:    childDirectoryDiscoveryPlan{kind: childDirectoryStandard, selected: true},
		},
		{
			name:           "opaque materialization carries retained evidence for proven branch",
			rules:          opaqueFileOnly,
			request:        incrementalDirectoryRequest{directory: root, selected: false, mode: incrementalDiscoveryOpaqueMaterialization},
			retainEvidence: true,
			child:          dirA,
			path:           "proven",
			want:           childDirectoryDiscoveryPlan{kind: childDirectoryOpaqueMaterialization, expectedEvidence: evidence},
		},
		{
			name:    "opaque materialization skips unproven unselected child",
			rules:   opaqueRules,
			request: incrementalDirectoryRequest{directory: root, selected: false, mode: incrementalDiscoveryOpaqueMaterialization},
			child:   dirB,
			path:    "unproven",
			want:    childDirectoryDiscoveryPlan{},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			discovery := makeDiscovery(t, tc.rules, tc.request, tc.retainEvidence)
			if got := discovery.planChildDirectory(tc.child, tc.path); got != tc.want {
				t.Fatalf("planChildDirectory() = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestJoinValidatedChildPathMatchesAppendOutputPath(t *testing.T) {
	cases := []struct {
		parent string
		name   string
	}{
		{parent: "", name: "docs"},
		{parent: "docs", name: "guide"},
		{parent: "资料/照片", name: "Café"},
		{parent: "a/b/c", name: "👨‍👩‍👧‍👦"},
	}
	for _, tc := range cases {
		entry := jobDirectoryEntry(t, transferID[catalog.DirectoryID](0xfb), tc.name)
		want, err := appendOutputPath(tc.parent, entry.Name())
		if err != nil {
			t.Fatalf("appendOutputPath(%q, %q) err = %v", tc.parent, entry.Name(), err)
		}
		if got := joinValidatedChildPath(tc.parent, entry.Name()); got != want {
			t.Fatalf("joinValidatedChildPath(%q, %q) = %q, want %q", tc.parent, entry.Name(), got, want)
		}
	}
}

type modeRecordingCatalog struct {
	inner           CatalogReader
	continuousOpens atomic.Int32
	onDemandOpens   atomic.Int32
	invalidOpens    atomic.Int32
}

func (c *modeRecordingCatalog) OpenDirectoryPages(
	ctx context.Context,
	directory catalog.DirectoryID,
	mode catalog.PageReadMode,
) (catalog.DirectoryPageCursor, error) {
	switch mode {
	case catalog.PageReadContinuous:
		c.continuousOpens.Add(1)
	case catalog.PageReadOnDemand:
		c.onDemandOpens.Add(1)
	default:
		c.invalidOpens.Add(1)
	}
	return c.inner.OpenDirectoryPages(ctx, directory, mode)
}

func TestTransferJobUsesContinuousModeForDiscoveryAndOnDemandForStreamingReplay(t *testing.T) {
	share := transferID[catalog.ShareInstance](0xe4)
	root := transferID[catalog.DirectoryID](0xe5)
	sub := transferID[catalog.DirectoryID](0xe6)
	rootFile := transferID[catalog.FileID](0xe7)
	subFile := transferID[catalog.FileID](0xe8)

	rootSnapshot := pagedJobSnapshot(
		t, share, root, 1,
		[]catalog.Entry{jobDirectoryEntry(t, sub, "a-sub")},
		[]catalog.Entry{jobEntry(t, rootFile, "z-root.bin", 1)},
	)
	subSnapshot := jobSnapshot(t, share, sub, 2, jobEntry(t, subFile, "sub.bin", 1))
	base := &countingJobCatalog{
		snapshots: map[catalog.DirectoryID]catalog.DirectorySnapshot{
			root: rootSnapshot,
			sub:  subSnapshot,
		},
		loads: make(map[catalog.DirectoryID]int),
	}
	recorded := &modeRecordingCatalog{inner: base}
	revisions := &jobRevisionClient{
		opened: map[catalog.FileID]OpenedRevision{
			rootFile: mustTestRevision(t, share, rootFile, 1, 1),
			subFile:  mustTestRevision(t, share, subFile, 2, 1),
		},
		failures: make(map[catalog.FileID]error),
	}
	rules, _ := NewSelectionRules(true, nil)
	zeroBudget := uint64(0)
	job, err := newTestTransferJob(t, testTransferJobConfig{
		ShareInstance:             share,
		SyntheticRoot:             root,
		Rules:                     rules,
		MultiPageReplayCacheBytes: &zeroBudget,
		Catalog:                   recorded,
		Revisions:                 revisions,
		Blocks:                    scriptedRangeReader{},
		Materializer:              newJobOutput(share),
	})
	if err != nil {
		t.Fatal(err)
	}

	result := job.Run(context.Background())
	if result.Outcome != DirectTreeOutcomeSuccess || result.SucceededFiles != 2 {
		t.Fatalf("result = %+v, want success with 2 files", result)
	}
	// Discovery walks root + sub in PageReadContinuous mode (2 opens); uncached
	// Phase 1 & 2 replay of root open in PageReadOnDemand mode (2 opens).
	if recorded.continuousOpens.Load() != 2 || recorded.onDemandOpens.Load() != 2 || recorded.invalidOpens.Load() != 0 {
		t.Fatalf("continuous=%d onDemand=%d invalid=%d, want 2, 2, 0",
			recorded.continuousOpens.Load(), recorded.onDemandOpens.Load(), recorded.invalidOpens.Load())
	}
}

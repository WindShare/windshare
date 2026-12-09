package browsecache

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/windshare/windshare/core/catalog"
)

func makeNamedPage(
	t *testing.T,
	dir catalog.DirectoryID,
	gen catalog.DirectoryGeneration,
	index, count uint32,
	prev catalog.PageCommitment,
	name string,
) catalog.CatalogPage {
	t.Helper()
	var share catalog.ShareInstance
	share[0] = 0x42
	var fileID catalog.FileID
	fileID[0] = dir[0]
	fileID[1] = byte(index + 1)
	fileID[2] = byte(len(name))
	entry, err := catalog.NewFileEntry(fileID, name, 64, catalog.ModifiedTime{})
	if err != nil {
		t.Fatalf("NewFileEntry(%q): %v", name, err)
	}
	page, _, err := catalog.NewCatalogPage(catalog.CatalogPageSpec{
		ShareInstance: share,
		DirectoryID:   dir,
		Generation:    gen,
		PageIndex:     index,
		PageCount:     count,
		Previous:      prev,
		Entries:       []catalog.Entry{entry},
	})
	if err != nil {
		t.Fatalf("NewCatalogPage(%d): %v", index, err)
	}
	return page
}

func makeForkAfterPage0(
	t *testing.T,
	base []catalog.CatalogPage,
	forkSize uint64,
) []catalog.CatalogPage {
	t.Helper()
	fork := make([]catalog.CatalogPage, len(base))
	fork[0] = base[0]
	prev := fork[0].Commitment()
	for idx := uint32(1); idx < uint32(len(base)); idx++ {
		page := testCatalogPageWithOptions(
			t,
			base[0].DirectoryID(),
			base[0].Generation(),
			idx,
			uint32(len(base)),
			prev,
			forkSize,
			base[0].OmittedCount(),
		)
		fork[idx] = page
		prev = page.Commitment()
	}
	return fork
}

func TestFetchBatchBoundsMemoryAcrossRingWrapAndPreservesChain(t *testing.T) {
	var dir catalog.DirectoryID
	dir[0] = 0x91
	var gen catalog.DirectoryGeneration
	gen[0] = 0x10

	pages := makePages(t, dir, gen, 25)
	pageBytes := pages[0].EstimatedMemoryBytes()
	maxBytes := pageBytes * 3

	batch := NewFetchBatch(dir, maxBytes)
	for i, page := range pages {
		if err := batch.Append(page); err != nil {
			t.Fatalf("Append(%d): %v", i, err)
		}
		if batch.RetainedBytes() > maxBytes {
			t.Fatalf("step %d: RetainedBytes=%d exceeds maxBytes=%d", i, batch.RetainedBytes(), maxBytes)
		}
		wantCount := min(i+1, 3)
		if batch.RetainedCount() != wantCount {
			t.Fatalf("step %d: RetainedCount=%d, want %d", i, batch.RetainedCount(), wantCount)
		}
		if !batch.HasTarget() || batch.Target().PageIndex() != uint32(i) {
			t.Fatalf("step %d: Target page=%d, want %d", i, batch.Target().PageIndex(), i)
		}
	}

	// Verify exact trailing suffix [22, 23, 24], page-0 anchor retention, and zeroed inactive ring slots.
	var retained []uint32
	_ = batch.forEachRetained(func(page catalog.CatalogPage) error {
		retained = append(retained, page.PageIndex())
		return nil
	})
	if len(retained) != 3 || retained[0] != 22 || retained[1] != 23 || retained[2] != 24 {
		t.Fatalf("retained page indices = %v, want [22 23 24]", retained)
	}
	if !batch.hasPage0 || batch.page0Commitment != pages[0].Commitment() {
		t.Fatal("page-0 commitment anchor lost after prefix eviction")
	}
	activeSlots := make(map[int]bool, batch.ringCount)
	for i := range batch.ringCount {
		activeSlots[(batch.ringHead+i)%len(batch.ring)] = true
	}
	for slot, entry := range batch.ring {
		if !activeSlots[slot] && (!entry.page.Commitment().IsZero() || entry.bytes != 0) {
			t.Fatalf("inactive ring slot %d retained non-zero entry", slot)
		}
	}

	// Variable-sized pages: a larger page evicts multiple smaller pages atomically.
	small0 := makeNamedPage(t, dir, gen, 0, 3, catalog.PageCommitment{}, "a-00")
	small1 := makeNamedPage(t, dir, gen, 1, 3, small0.Commitment(), "b-01")
	wideName := "c-" + fmt.Sprintf("%0160d", 2)
	large2 := makeNamedPage(t, dir, gen, 2, 3, small1.Commitment(), wideName)
	varBudget := small0.EstimatedMemoryBytes() + small1.EstimatedMemoryBytes()
	if large2.EstimatedMemoryBytes() <= small0.EstimatedMemoryBytes() || large2.EstimatedMemoryBytes() > varBudget {
		t.Fatalf("unexpected variable page sizes: small=%d large=%d budget=%d",
			small0.EstimatedMemoryBytes(), large2.EstimatedMemoryBytes(), varBudget)
	}
	varBatch := NewFetchBatch(dir, varBudget)
	for _, p := range []catalog.CatalogPage{small0, small1, large2} {
		if err := varBatch.Append(p); err != nil {
			t.Fatalf("varBatch.Append(%d): %v", p.PageIndex(), err)
		}
	}
	if varBatch.RetainedCount() != 1 || varBatch.RetainedBytes() != large2.EstimatedMemoryBytes() {
		t.Fatalf("variable eviction retained=(%d, %d), want (1, %d)",
			varBatch.RetainedCount(), varBatch.RetainedBytes(), large2.EstimatedMemoryBytes())
	}
}

func TestFetchBatchRejectsSequenceAndOrderViolations(t *testing.T) {
	ctx := context.Background()
	var dir, otherDir catalog.DirectoryID
	dir[0], otherDir[0] = 0x92, 0x93
	var gen1, gen2 catalog.DirectoryGeneration
	gen1[0], gen2[0] = 0x21, 0x22

	pages1 := makePages(t, dir, gen1, 4)
	pages2 := makePages(t, dir, gen2, 4)

	zeroBatch := FetchBatch{}
	if err := zeroBatch.Append(pages1[0]); !errors.Is(err, catalog.ErrPageSequence) {
		t.Fatalf("zero batch Append err = %v, want ErrPageSequence", err)
	}

	wrongDirBatch := NewFetchBatch(otherDir, DefaultMaxBytes)
	if err := wrongDirBatch.Append(pages1[0]); !errors.Is(err, catalog.ErrPageSequence) {
		t.Fatalf("wrong dir Append err = %v, want ErrPageSequence", err)
	}

	// Gap in page index.
	gapBatch := NewFetchBatch(dir, DefaultMaxBytes)
	if err := gapBatch.Append(pages1[0]); err != nil {
		t.Fatal(err)
	}
	if err := gapBatch.Append(pages1[2]); !errors.Is(err, catalog.ErrPageSequence) {
		t.Fatalf("index gap Append err = %v, want ErrPageSequence", err)
	}

	// Generation switch mid-batch.
	switchBatch := NewFetchBatch(dir, DefaultMaxBytes)
	if err := switchBatch.Append(pages1[0]); err != nil {
		t.Fatal(err)
	}
	if err := switchBatch.Append(pages2[1]); !errors.Is(err, catalog.ErrPageSequence) {
		t.Fatalf("generation switch Append err = %v, want ErrPageSequence", err)
	}

	// Broken hash-chain predecessor commitment.
	forked1 := makePagesWithOptions(t, dir, gen1, 4, 128, 0)
	brokenBatch := NewFetchBatch(dir, DefaultMaxBytes)
	if err := brokenBatch.Append(pages1[0]); err != nil {
		t.Fatal(err)
	}
	if err := brokenBatch.Append(forked1[1]); !errors.Is(err, catalog.ErrPageSequence) {
		t.Fatalf("broken chain Append err = %v, want ErrPageSequence", err)
	}

	// Non-monotonic entry names across page boundary.
	p0 := makeNamedPage(t, dir, gen1, 0, 2, catalog.PageCommitment{}, "z-last.bin")
	p1OutOfOrder := makeNamedPage(t, dir, gen1, 1, 2, p0.Commitment(), "a-first.bin")
	orderBatch := NewFetchBatch(dir, DefaultMaxBytes)
	if err := orderBatch.Append(p0); err != nil {
		t.Fatal(err)
	}
	if err := orderBatch.Append(p1OutOfOrder); !errors.Is(err, catalog.ErrPageSequence) {
		t.Fatalf("canonical order violation err = %v, want ErrPageSequence", err)
	}

	// Mismatched directory between token and standalone batch is rejected by CommitFetch.
	store := NewStore(DefaultMaxDirs, DefaultMaxBytes, DefaultMaxCursors)
	defer store.Close()
	otherBatch := NewFetchBatch(otherDir, DefaultMaxBytes)
	otherPages := makePages(t, otherDir, gen1, 1)
	if err := otherBatch.Append(otherPages[0]); err != nil {
		t.Fatal(err)
	}
	tok, _, _ := store.BeginFetch(dir, 0, false)
	if kept, err := store.CommitFetch(ctx, &tok, &otherBatch, &stubCursor{}, nil, DefaultMaxBytes); !errors.Is(err, catalog.ErrPageSequence) || kept {
		t.Fatalf("mismatched dir CommitFetch = (%v, %v), want (false, ErrPageSequence)", kept, err)
	}
}

func TestFetchBatchLateRefreshPreservesPage0AnchorAndDetectsMidChainEquivocation(t *testing.T) {
	ctx := context.Background()
	var dir catalog.DirectoryID
	dir[0] = 0x94
	var gen1, gen2 catalog.DirectoryGeneration
	gen1[0], gen2[0] = 0x31, 0x32

	pages1 := makePages(t, dir, gen1, 8)
	pages2 := makePages(t, dir, gen2, 8)
	pageBytes := pages1[0].EstimatedMemoryBytes()

	t.Run("cross-generation late refresh preserves page-0 anchor after prefix eviction", func(t *testing.T) {
		store := NewStore(DefaultMaxDirs, pageBytes*2, DefaultMaxCursors)
		defer store.Close()

		// Seed G1 up to page 5.
		tok1, _, _ := store.BeginFetch(dir, 5, false)
		b1 := makeBatch(t, tok1, pages1[:6])
		if kept, err := store.CommitFetch(ctx, &tok1, &b1, &stubCursor{}, nil, DefaultMaxBytes); err != nil || !kept {
			t.Fatalf("seed G1 = (%v, %v)", kept, err)
		}

		// Force-refresh to late page 5 on new generation G2: pages 0..3 slide out of the 2-page window.
		tok2, _, _ := store.BeginFetch(dir, 5, true)
		b2 := makeBatch(t, tok2, pages2[:6])
		if b2.RetainedCount() != 2 || b2.RetainedBytes() > pageBytes*2 {
			t.Fatalf("G2 late refresh batch retained=(%d, %d), want <= 2 pages", b2.RetainedCount(), b2.RetainedBytes())
		}
		if kept, err := store.CommitFetch(ctx, &tok2, &b2, &stubCursor{}, nil, DefaultMaxBytes); err != nil || !kept {
			t.Fatalf("commit G2 late refresh = (%v, %v)", kept, err)
		}
		if _, ok := store.Get(dir, 4); !ok {
			t.Fatal("expected G2 page 4 retained in trailing window")
		}
		if _, ok := store.Get(dir, 5); !ok {
			t.Fatal("expected G2 page 5 retained in trailing window")
		}

		// Rewinding to evicted G2 page 0 with a forked G2 page 0 must still fail via preserved page0Commitment.
		forkG2 := makePagesWithOptions(t, dir, gen2, 8, 256, 0)
		tokRewind, _, _ := store.BeginFetch(dir, 0, false)
		bRewind := makeBatch(t, tokRewind, forkG2[:1])
		if kept, err := store.CommitFetch(ctx, &tokRewind, &bRewind, &stubCursor{}, nil, DefaultMaxBytes); !errors.Is(err, catalog.ErrPageSequence) || kept {
			t.Fatalf("forked G2 page 0 rewind = (%v, %v), want (false, ErrPageSequence)", kept, err)
		}
	})

	t.Run("mid-chain same-generation equivocation rejected before eviction hides fork", func(t *testing.T) {
		store := NewStore(DefaultMaxDirs, pageBytes*2, DefaultMaxCursors)
		defer store.Close()

		// Cache G1 pages [1, 2] and park cursor@3.
		c1 := &stubCursor{}
		tokSeed, _, _ := store.BeginFetch(dir, 2, false)
		bSeed := makeBatch(t, tokSeed, pages1[:3])
		if kept, err := store.CommitFetch(ctx, &tokSeed, &bSeed, c1, nil, DefaultMaxBytes); err != nil || !kept {
			t.Fatalf("seed G1 = (%v, %v)", kept, err)
		}

		// Fork shares identical page 0 commitment with G1, diverges at page 1..7.
		fork := makeForkAfterPage0(t, pages1, 512)
		tokRefresh, _, _ := store.BeginFetch(dir, 7, true)
		defer store.AbortFetch(&tokRefresh)
		batch := tokRefresh.NewBatch()
		var appendErr error
		appended := 0
		for _, page := range fork {
			if err := batch.Append(page); err != nil {
				appendErr = err
				break
			}
			appended++
		}
		if !errors.Is(appendErr, catalog.ErrPageSequence) {
			t.Fatalf("mid-chain fork append err = %v, want ErrPageSequence", appendErr)
		}
		if appended >= len(fork) {
			t.Fatalf("expected fail-fast rejection before scanning all %d pages, got %d", len(fork), appended)
		}
		// Existing G1 cache and parked cursor remain intact.
		if got, ok := store.Get(dir, 2); !ok || got.Commitment() != pages1[2].Commitment() {
			t.Fatalf("resident G1 page 2 disturbed after rejected fork: ok=%v", ok)
		}
		tokCheck, gotCursor, nextIdx := store.BeginFetch(dir, 3, false)
		if gotCursor != c1 || nextIdx != 3 {
			t.Fatalf("parked cursor disturbed after rejected fork: (%v, %d)", gotCursor, nextIdx)
		}
		store.AbortFetch(&tokCheck)
	})

	t.Run("oversized target still commits metadata invalidates prefetch and empty batch prunes cleanly", func(t *testing.T) {
		store := NewStore(DefaultMaxDirs, pageBytes-1, DefaultMaxCursors)
		defer store.Close()
		prefetch := newFakePrefetchSink()
		prefetch.RecordPrefetchedDirectory(dir, pages1)

		tok, _, _ := store.BeginFetch(dir, 7, true)
		batch := makeBatch(t, tok, pages2)
		if batch.RetainedCount() != 0 || batch.RetainedBytes() != 0 || !batch.HasTarget() {
			t.Fatalf("oversized batch retained=(%d, %d) hasTarget=%v, want (0, 0, true)",
				batch.RetainedCount(), batch.RetainedBytes(), batch.HasTarget())
		}
		if kept, err := store.CommitFetch(ctx, &tok, &batch, nil, prefetch, DefaultMaxBytes); err != nil || kept {
			t.Fatalf("oversized terminal CommitFetch = (%v, %v)", kept, err)
		}
		if _, exists := prefetch.dirs[dir]; exists || prefetch.invalidations != 1 {
			t.Fatalf("stale G1 prefetch not invalidated by oversized G2 target: exists=%v invalidations=%d",
				exists, prefetch.invalidations)
		}

		// Empty / nil batch releases token and leaves no leaked dirState.
		var emptyDir catalog.DirectoryID
		emptyDir[0] = 0x95
		tokEmpty, _, _ := store.BeginFetch(emptyDir, 0, false)
		emptyBatch := tokEmpty.NewBatch()
		if kept, err := store.CommitFetch(ctx, &tokEmpty, &emptyBatch, &stubCursor{}, nil, DefaultMaxBytes); err != nil || kept {
			t.Fatalf("empty batch CommitFetch = (%v, %v), want (false, nil)", kept, err)
		}
		store.mu.Lock()
		_, leaked := store.dirs[emptyDir]
		store.mu.Unlock()
		if leaked {
			t.Fatal("empty batch CommitFetch leaked idle dirState")
		}
	})
}

func TestFetchBatchBoundsDefaultBudgetOnWideDirectoryRefresh(t *testing.T) {
	ctx := context.Background()
	var dir catalog.DirectoryID
	dir[0] = 0x96
	var gen catalog.DirectoryGeneration
	gen[0] = 0x41
	var share catalog.ShareInstance
	share[0] = 0x42

	// 120 full 256-entry pages (~5 MiB decoded total), refreshing well past the
	// 2 MiB DefaultMaxBytes budget.
	const totalPages = uint32(120)
	store := NewStore(DefaultMaxDirs, DefaultMaxBytes, DefaultMaxCursors)
	defer store.Close()

	tok, _, _ := store.BeginFetch(dir, totalPages-1, true)
	batch := tok.NewBatch()
	var prev catalog.PageCommitment
	var totalStreamBytes uint64
	for pageIdx := range totalPages {
		entries := make([]catalog.Entry, catalog.MaxCatalogPageEntries)
		for entryIdx := range catalog.MaxCatalogPageEntries {
			var fileID catalog.FileID
			fileID[0] = dir[0]
			fileID[1] = byte(pageIdx >> 8)
			fileID[2] = byte(pageIdx)
			fileID[3] = byte(entryIdx + 1)
			entry, err := catalog.NewFileEntry(
				fileID,
				fmt.Sprintf("p%04d-item-%03d.bin", pageIdx, entryIdx),
				1024,
				catalog.ModifiedTime{},
			)
			if err != nil {
				t.Fatalf("NewFileEntry: %v", err)
			}
			entries[entryIdx] = entry
		}
		page, _, err := catalog.NewCatalogPage(catalog.CatalogPageSpec{
			ShareInstance: share,
			DirectoryID:   dir,
			Generation:    gen,
			PageIndex:     pageIdx,
			PageCount:     totalPages,
			Previous:      prev,
			Entries:       entries,
		})
		if err != nil {
			t.Fatalf("NewCatalogPage(%d): %v", pageIdx, err)
		}
		prev = page.Commitment()
		totalStreamBytes += page.EstimatedMemoryBytes()
		if err := batch.Append(page); err != nil {
			t.Fatalf("Append(%d): %v", pageIdx, err)
		}
		if batch.RetainedBytes() > DefaultMaxBytes {
			t.Fatalf("page %d: RetainedBytes=%d exceeds DefaultMaxBytes=%d",
				pageIdx, batch.RetainedBytes(), DefaultMaxBytes)
		}
	}
	if totalStreamBytes <= DefaultMaxBytes*2 {
		t.Fatalf("test fixture too small to exercise eviction: totalStreamBytes=%d", totalStreamBytes)
	}
	if len(batch.ring) >= int(totalPages) {
		t.Fatalf("ring buffer grew to %d slots (totalPages=%d), expected bounded window", len(batch.ring), totalPages)
	}
	retainedBeforeCommit := batch.RetainedCount()
	if _, err := store.CommitFetch(ctx, &tok, &batch, nil, nil, DefaultMaxBytes); err != nil {
		t.Fatalf("CommitFetch wide refresh: %v", err)
	}
	if _, ok := store.Get(dir, 0); ok {
		t.Fatal("expected evicted page 0 absent from cache")
	}
	if _, ok := store.Get(dir, totalPages-1); !ok {
		t.Fatal("expected refreshed target page cached")
	}
	if _, ok := store.Get(dir, totalPages-uint32(retainedBeforeCommit)); !ok {
		t.Fatal("expected oldest page of trailing window cached")
	}
	store.mu.Lock()
	cachedBytes := store.cachedBytes
	store.mu.Unlock()
	if cachedBytes == 0 || cachedBytes > DefaultMaxBytes {
		t.Fatalf("store.cachedBytes=%d, want (0, %d]", cachedBytes, DefaultMaxBytes)
	}
}

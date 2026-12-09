package browsecache

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/windshare/windshare/core/catalog"
)

type stubCursor struct {
	onClose func()
}

func (s *stubCursor) Next(context.Context) (catalog.CatalogPage, bool, error) {
	return catalog.CatalogPage{}, false, nil
}

func (s *stubCursor) Close() error {
	if s.onClose != nil {
		s.onClose()
	}
	return nil
}

type fakePrefetchSink struct {
	mu            sync.Mutex
	dirs          map[catalog.DirectoryID][]catalog.CatalogPage
	records       int
	invalidations int
}

func newFakePrefetchSink() *fakePrefetchSink {
	return &fakePrefetchSink{dirs: make(map[catalog.DirectoryID][]catalog.CatalogPage)}
}

func (f *fakePrefetchSink) RecordPrefetchedDirectory(dir catalog.DirectoryID, pages []catalog.CatalogPage) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.dirs[dir] = append([]catalog.CatalogPage(nil), pages...)
	f.records++
}

func (f *fakePrefetchSink) InvalidatePrefetchedDirectoryGeneration(dir catalog.DirectoryID, gen catalog.DirectoryGeneration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	pages, ok := f.dirs[dir]
	if !ok || (len(pages) > 0 && pages[0].Generation() == gen) {
		return
	}
	delete(f.dirs, dir)
	f.invalidations++
}

func testCatalogPageWithOptions(
	t *testing.T,
	dir catalog.DirectoryID,
	gen catalog.DirectoryGeneration,
	index, count uint32,
	prev catalog.PageCommitment,
	size uint64,
	omitted uint64,
) catalog.CatalogPage {
	t.Helper()
	var share catalog.ShareInstance
	share[0] = 0x42
	var fileID catalog.FileID
	fileID[0] = dir[0]
	fileID[1] = byte(index + 1)
	entry, err := catalog.NewFileEntry(fileID, fmt.Sprintf("item-%03d.bin", index), size, catalog.ModifiedTime{})
	if err != nil {
		t.Fatalf("NewFileEntry: %v", err)
	}
	page, _, err := catalog.NewCatalogPage(catalog.CatalogPageSpec{
		ShareInstance: share,
		DirectoryID:   dir,
		Generation:    gen,
		PageIndex:     index,
		PageCount:     count,
		Previous:      prev,
		Entries:       []catalog.Entry{entry},
		OmittedCount:  omitted,
	})
	if err != nil {
		t.Fatalf("NewCatalogPage: %v", err)
	}
	return page
}

func testCatalogPage(
	t *testing.T,
	dir catalog.DirectoryID,
	gen catalog.DirectoryGeneration,
	index, count uint32,
	prev catalog.PageCommitment,
) catalog.CatalogPage {
	t.Helper()
	return testCatalogPageWithOptions(t, dir, gen, index, count, prev, 64, 0)
}

func makePagesWithOptions(
	t *testing.T,
	dir catalog.DirectoryID,
	gen catalog.DirectoryGeneration,
	count uint32,
	size uint64,
	omitted uint64,
) []catalog.CatalogPage {
	t.Helper()
	pages := make([]catalog.CatalogPage, 0, count)
	var prev catalog.PageCommitment
	for idx := range count {
		page := testCatalogPageWithOptions(t, dir, gen, idx, count, prev, size, omitted)
		pages = append(pages, page)
		prev = page.Commitment()
	}
	return pages
}

func makePages(
	t *testing.T,
	dir catalog.DirectoryID,
	gen catalog.DirectoryGeneration,
	count uint32,
) []catalog.CatalogPage {
	t.Helper()
	return makePagesWithOptions(t, dir, gen, count, 64, 0)
}

func makeBatch(t *testing.T, tok FetchToken, pages []catalog.CatalogPage) FetchBatch {
	t.Helper()
	batch := tok.NewBatch()
	for _, page := range pages {
		if err := batch.Append(page); err != nil {
			t.Fatalf("batch.Append(page %d): %v", page.PageIndex(), err)
		}
	}
	return batch
}

func appendBatch(tok FetchToken, pages []catalog.CatalogPage) (FetchBatch, error) {
	batch := tok.NewBatch()
	for _, page := range pages {
		if err := batch.Append(page); err != nil {
			return batch, err
		}
	}
	return batch, nil
}

func TestStorePageLRUWindowPrefetchAndClose(t *testing.T) {
	ctx := context.Background()
	var gen catalog.DirectoryGeneration
	gen[0] = 1

	store := NewStore(2, DefaultMaxBytes, DefaultMaxCursors)
	var dir1, dir2, dir3 catalog.DirectoryID
	dir1[0], dir2[0], dir3[0] = 1, 2, 3
	p1 := testCatalogPage(t, dir1, gen, 0, 1, catalog.PageCommitment{})
	p2 := testCatalogPage(t, dir2, gen, 0, 1, catalog.PageCommitment{})
	p3 := testCatalogPage(t, dir3, gen, 0, 1, catalog.PageCommitment{})

	commitSingle := func(dir catalog.DirectoryID, page catalog.CatalogPage) {
		tok, _, _ := store.BeginFetch(dir, 0, false)
		batch := makeBatch(t, tok, []catalog.CatalogPage{page})
		if _, err := store.CommitFetch(ctx, &tok, &batch, nil, nil, DefaultMaxBytes); err != nil {
			t.Fatalf("CommitFetch: %v", err)
		}
	}

	commitSingle(dir1, p1)
	commitSingle(dir2, p2)
	if _, ok := store.Get(dir1, 0); !ok {
		t.Fatal("expected dir1 cache hit")
	}
	commitSingle(dir3, p3)
	if store.DirCount() != 2 {
		t.Fatalf("DirCount = %d, want 2", store.DirCount())
	}
	if _, ok := store.Get(dir2, 0); ok {
		t.Fatal("expected dir2 evicted as LRU")
	}
	if _, ok := store.Get(dir1, 0); !ok {
		t.Fatal("expected touched dir1 retained")
	}

	// Sliding page window inside one wide directory suppresses incomplete prefetch.
	var wideDir catalog.DirectoryID
	wideDir[0] = 0x20
	wide := makePages(t, wideDir, gen, 3)
	prefetch := newFakePrefetchSink()
	store.SetMaxBytes(wide[0].EstimatedMemoryBytes() * 2)
	tok, _, _ := store.BeginFetch(wideDir, 2, false)
	wideBatch := makeBatch(t, tok, wide)
	if wideBatch.RetainedCount() != 2 || wideBatch.RetainedBytes() != wide[0].EstimatedMemoryBytes()*2 {
		t.Fatalf("wide batch retained=(%d, %d), want (2, %d)",
			wideBatch.RetainedCount(), wideBatch.RetainedBytes(), wide[0].EstimatedMemoryBytes()*2)
	}
	if _, err := store.CommitFetch(ctx, &tok, &wideBatch, nil, prefetch, DefaultMaxBytes); err != nil {
		t.Fatalf("wide CommitFetch: %v", err)
	}
	if _, ok := store.Get(wideDir, 0); ok {
		t.Fatal("expected oldest page 0 evicted from 2-page window")
	}
	if _, ok := store.Get(wideDir, 1); !ok {
		t.Fatal("expected page 1 retained in window")
	}
	if _, ok := store.Get(wideDir, 2); !ok {
		t.Fatal("expected page 2 retained in window")
	}
	if prefetch.records != 0 {
		t.Fatalf("incomplete evicted directory must not record prefetch: records=%d", prefetch.records)
	}

	// Close clears entries and rejects late commits.
	store.Close()
	if store.DirCount() != 0 || store.CursorCount() != 0 {
		t.Fatalf("after Close DirCount=%d CursorCount=%d, want 0/0", store.DirCount(), store.CursorCount())
	}
	tokLate, _, _ := store.BeginFetch(dir1, 0, false)
	lateBatch := makeBatch(t, tokLate, []catalog.CatalogPage{p1})
	if kept, err := store.CommitFetch(ctx, &tokLate, &lateBatch, &stubCursor{}, nil, DefaultMaxBytes); err != nil || kept {
		t.Fatalf("late CommitFetch after Close = (%v, %v), want (false, nil)", kept, err)
	}
	if _, ok := store.Get(dir1, 0); ok {
		t.Fatal("late CommitFetch repopulated closed Store")
	}
}

func TestStoreCursorOwnershipEvictionAndGenerationTransitions(t *testing.T) {
	ctx := context.Background()
	var closeCount atomic.Int64
	newCursor := func() *stubCursor {
		return &stubCursor{onClose: func() { closeCount.Add(1) }}
	}
	store := NewStore(DefaultMaxDirs, DefaultMaxBytes, 2)
	var dir1, dir2, dir3 catalog.DirectoryID
	dir1[0], dir2[0], dir3[0] = 1, 2, 3
	var gen1, gen2 catalog.DirectoryGeneration
	gen1[0], gen2[0] = 0x11, 0x22

	pages1 := makePages(t, dir1, gen1, 6)
	pages2 := makePages(t, dir1, gen2, 6)
	dir2Pages := makePages(t, dir2, gen1, 3)
	dir3Pages := makePages(t, dir3, gen1, 3)

	// Park dir1@4 (G1).
	c1 := newCursor()
	tok1, _, _ := store.BeginFetch(dir1, 3, false)
	b1 := makeBatch(t, tok1, pages1[:4])
	kept, err := store.CommitFetch(ctx, &tok1, &b1, c1, nil, DefaultMaxBytes)
	if err != nil || !kept {
		t.Fatalf("park G1@4 = (%v, %v)", kept, err)
	}
	// Behind-target BeginFetch leaves c1 parked; matching target checks out exclusively.
	tokBehind, gotBehind, _ := store.BeginFetch(dir1, 2, false)
	if gotBehind != nil {
		t.Fatalf("BeginFetch(target < nextIndex) returned %v, want nil", gotBehind)
	}
	store.AbortFetch(&tokBehind)

	tokTake, gotTake, idxTake := store.BeginFetch(dir1, 4, false)
	if gotTake != c1 || idxTake != 4 {
		t.Fatalf("BeginFetch(4) = (%v, %d), want (%v, 4)", gotTake, idxTake, c1)
	}
	tokSecond, gotSecond, _ := store.BeginFetch(dir1, 4, false)
	if gotSecond != nil {
		t.Fatalf("concurrent BeginFetch returned shared cursor %v", gotSecond)
	}
	store.AbortFetch(&tokSecond)

	// Re-park c1 at nextIndex=5 (G1), then verify Issue #1: a fresher G2 page 0
	// commit (forceRefresh=false) replaces G1@5 instead of discarding G2@1.
	bTake := makeBatch(t, tokTake, pages1[4:5])
	if kept, err := store.CommitFetch(ctx, &tokTake, &bTake, c1, nil, DefaultMaxBytes); err != nil || !kept {
		t.Fatalf("re-park G1@5 = (%v, %v)", kept, err)
	}
	c2 := newCursor()
	tokGen2, gotForGen2, _ := store.BeginFetch(dir1, 0, false)
	if gotForGen2 != nil {
		t.Fatalf("expected nil cursor for page 0 while G1@5 parked")
	}
	bGen2 := makeBatch(t, tokGen2, pages2[:1])
	if kept, err := store.CommitFetch(ctx, &tokGen2, &bGen2, c2, nil, DefaultMaxBytes); err != nil || !kept {
		t.Fatalf("G2@1 commit = (%v, %v), want (true, nil)", kept, err)
	}
	if closeCount.Load() != 1 {
		t.Fatalf("stale G1@5 cursor was not closed on G2 transition: closes=%d", closeCount.Load())
	}
	tokNextG2, gotG2, idxG2 := store.BeginFetch(dir1, 1, false)
	if gotG2 != c2 || idxG2 != 1 {
		t.Fatalf("next G2 step got (%v, %d), want (%v, 1)", gotG2, idxG2, c2)
	}
	// Issue #2: park c2@5 (G2), then start a newer request at page 0 (same G2) ->
	// newer active cursor c3@1 must replace stale c2@5 so forward paging stays O(1).
	bNextG2 := makeBatch(t, tokNextG2, pages2[1:5])
	if kept, err := store.CommitFetch(ctx, &tokNextG2, &bNextG2, c2, nil, DefaultMaxBytes); err != nil || !kept {
		t.Fatalf("park G2@5 = (%v, %v)", kept, err)
	}
	c3 := newCursor()
	tokBack, _, _ := store.BeginFetch(dir1, 0, false)
	bBack := makeBatch(t, tokBack, pages2[:1])
	if kept, err := store.CommitFetch(ctx, &tokBack, &bBack, c3, nil, DefaultMaxBytes); err != nil || !kept {
		t.Fatalf("same-gen back-nav commit = (%v, %v), want (true, nil)", kept, err)
	}
	if closeCount.Load() != 2 {
		t.Fatalf("far-ahead cursor was not replaced by newer active cursor: closes=%d", closeCount.Load())
	}
	tokVerify, gotC3, idxC3 := store.BeginFetch(dir1, 1, false)
	if gotC3 != c3 || idxC3 != 1 {
		t.Fatalf("after back-nav got (%v, %d), want (%v, 1)", gotC3, idxC3, c3)
	}
	bVerify := makeBatch(t, tokVerify, pages2[1:2])
	if kept, err := store.CommitFetch(ctx, &tokVerify, &bVerify, c3, nil, DefaultMaxBytes); err != nil || !kept {
		t.Fatalf("re-park c3@2 = (%v, %v)", kept, err)
	}

	// Exceeding cursor cap evicts and closes the oldest parked cursor outside the lock.
	tok2, _, _ := store.BeginFetch(dir2, 0, false)
	bDir2 := makeBatch(t, tok2, dir2Pages[:1])
	if _, err := store.CommitFetch(ctx, &tok2, &bDir2, newCursor(), nil, DefaultMaxBytes); err != nil {
		t.Fatal(err)
	}
	tok3, _, _ := store.BeginFetch(dir3, 0, false)
	bDir3 := makeBatch(t, tok3, dir3Pages[:1])
	if _, err := store.CommitFetch(ctx, &tok3, &bDir3, newCursor(), nil, DefaultMaxBytes); err != nil {
		t.Fatal(err)
	}
	if store.CursorCount() != 2 || closeCount.Load() != 3 {
		t.Fatalf("after cursor LRU eviction CursorCount=%d closeCount=%d, want 2 and 3", store.CursorCount(), closeCount.Load())
	}

	// Close is idempotent and closes all retained cursors once.
	store.Close()
	store.Close()
	if closeCount.Load() != 5 {
		t.Fatalf("closeCount after Close = %d, want 5", closeCount.Load())
	}
}

func TestStoreGuardsAgainstCanceledAndStaleConcurrentCommits(t *testing.T) {
	ctx := context.Background()
	var dir catalog.DirectoryID
	dir[0] = 0x55
	var gen1, gen2 catalog.DirectoryGeneration
	gen1[0], gen2[0] = 0x01, 0x02

	pages1 := makePages(t, dir, gen1, 6)
	pages2 := makePages(t, dir, gen2, 2)
	singleG2 := makePages(t, dir, gen2, 1)

	t.Run("canceled commit does not clobber newer refresh cache prefetch or cursor", func(t *testing.T) {
		store := NewStore(DefaultMaxDirs, DefaultMaxBytes, DefaultMaxCursors)
		prefetch := newFakePrefetchSink()
		var closes atomic.Int64

		// R1 starts on G1 page 4 (not canceled yet).
		ctx1, cancel1 := context.WithCancel(ctx)
		tok1, _, _ := store.BeginFetch(dir, 4, false)

		// R2 cancels R1 and commits G2:page0 + G2@1.
		cancel1()
		c2 := &stubCursor{onClose: func() { closes.Add(1) }}
		tok2, _, _ := store.BeginFetch(dir, 0, true)
		b2 := makeBatch(t, tok2, pages2[:1])
		if kept, err := store.CommitFetch(ctx, &tok2, &b2, c2, prefetch, DefaultMaxBytes); err != nil || !kept {
			t.Fatalf("R2 commit = (%v, %v)", kept, err)
		}
		// Seed a complete G2 prefetch to verify R1 cannot invalidate it.
		prefetch.RecordPrefetchedDirectory(dir, singleG2)

		// R1 reaches CommitFetch after cancellation.
		c1 := &stubCursor{onClose: func() { closes.Add(1) }}
		b1 := makeBatch(t, tok1, pages1[:5])
		kept, err := store.CommitFetch(ctx1, &tok1, &b1, c1, prefetch, DefaultMaxBytes)
		if !errors.Is(err, context.Canceled) || kept {
			t.Fatalf("canceled R1 CommitFetch = (%v, %v), want (false, context.Canceled)", kept, err)
		}
		gotPage, ok := store.Get(dir, 0)
		if !ok || gotPage.Generation() != gen2 {
			t.Fatalf("G2 page 0 cache clobbered: ok=%v gen=%x", ok, gotPage.Generation())
		}
		if _, leaked := store.Get(dir, 4); leaked {
			t.Fatal("stale G1 page 4 leaked into cache")
		}
		if prefetch.invalidations != 0 || len(prefetch.dirs[dir]) != 1 {
			t.Fatalf("G2 prefetch disturbed: invalidations=%d len=%d", prefetch.invalidations, len(prefetch.dirs[dir]))
		}
		if closes.Load() != 0 {
			t.Fatalf("G2@1 cursor unexpectedly closed: closes=%d", closes.Load())
		}
		tokCheck, gotC2, idx := store.BeginFetch(dir, 1, false)
		if gotC2 != c2 || idx != 1 {
			t.Fatalf("G2@1 cursor lost: got=(%v, %d)", gotC2, idx)
		}
		store.AbortFetch(&tokCheck)
		store.Close()
	})

	t.Run("non-canceled stale request after forceRefresh or fresher generation skips writeback cleanly", func(t *testing.T) {
		store := NewStore(DefaultMaxDirs, DefaultMaxBytes, DefaultMaxCursors)
		prefetch := newFakePrefetchSink()
		var closes atomic.Int64

		// Park initial G1@1 so R1 can reuse an older-origin cursor.
		c0 := &stubCursor{onClose: func() { closes.Add(1) }}
		tok0, _, _ := store.BeginFetch(dir, 0, false)
		b0 := makeBatch(t, tok0, pages1[:1])
		if kept, err := store.CommitFetch(ctx, &tok0, &b0, c0, prefetch, DefaultMaxBytes); err != nil || !kept {
			t.Fatalf("initial G1@1 commit = (%v, %v)", kept, err)
		}

		// R1 checks out reused G1 cursor (originSeq=1), R2 opens live G2 (originSeq=3, forceRefresh=false).
		tok1, reusedC, _ := store.BeginFetch(dir, 4, false)
		if reusedC != c0 {
			t.Fatal("expected R1 to check out c0")
		}
		tok2, _, _ := store.BeginFetch(dir, 0, false)
		b2 := makeBatch(t, tok2, singleG2)
		if kept, err := store.CommitFetch(ctx, &tok2, &b2, nil, prefetch, DefaultMaxBytes); err != nil || kept {
			t.Fatalf("R2 terminal G2 commit = (%v, %v), want (false, nil)", kept, err)
		}
		if len(prefetch.dirs[dir]) != 1 || prefetch.dirs[dir][0].Generation() != gen2 {
			t.Fatalf("expected complete G2 prefetch recorded")
		}

		// R1 (uncanceled!) finishes late with G1: must NOT error, must NOT overwrite G2 cache/prefetch/cursor.
		b1 := makeBatch(t, tok1, pages1[1:5])
		kept, err := store.CommitFetch(ctx, &tok1, &b1, reusedC, prefetch, DefaultMaxBytes)
		if err != nil || kept {
			t.Fatalf("stale uncanceled R1 CommitFetch = (%v, %v), want (false, nil)", kept, err)
		}
		if got, ok := store.Get(dir, 0); !ok || got.Generation() != gen2 {
			t.Fatalf("G2 cache overwritten by older reused cursor: ok=%v gen=%x", ok, got.Generation())
		}
		if prefetch.invalidations != 0 || prefetch.dirs[dir][0].Generation() != gen2 {
			t.Fatalf("G2 prefetch clobbered by older reused cursor: invalidations=%d", prefetch.invalidations)
		}
		if store.CursorCount() != 0 {
			t.Fatalf("stale G1 cursor should not have been parked: CursorCount=%d", store.CursorCount())
		}

		// Same-generation forceRefresh also blocks pre-refresh uncanceled requests.
		var gen3 catalog.DirectoryGeneration
		gen3[0] = 0x03
		pages3 := makePages(t, dir, gen3, 2)
		tokSeed3, _, _ := store.BeginFetch(dir, 1, false)
		bSeed3 := makeBatch(t, tokSeed3, pages3)
		if kept, err := store.CommitFetch(ctx, &tokSeed3, &bSeed3, nil, prefetch, DefaultMaxBytes); err != nil || kept {
			t.Fatalf("seed G3 commit = (%v, %v)", kept, err)
		}
		tokPreRefresh, _, _ := store.BeginFetch(dir, 1, false)
		cRefresh := &stubCursor{onClose: func() { closes.Add(1) }}
		tokRefresh, _, _ := store.BeginFetch(dir, 0, true)
		bRefresh := makeBatch(t, tokRefresh, pages3[:1])
		if kept, err := store.CommitFetch(ctx, &tokRefresh, &bRefresh, cRefresh, prefetch, DefaultMaxBytes); err != nil || !kept {
			t.Fatalf("same-gen forceRefresh commit = (%v, %v)", kept, err)
		}
		cStale := &stubCursor{onClose: func() { closes.Add(1) }}
		bPreRefresh := makeBatch(t, tokPreRefresh, pages3[1:2])
		if kept, err := store.CommitFetch(ctx, &tokPreRefresh, &bPreRefresh, cStale, prefetch, DefaultMaxBytes); err != nil || kept {
			t.Fatalf("pre-refresh stale commit = (%v, %v), want (false, nil)", kept, err)
		}
		if _, leaked := store.Get(dir, 1); leaked {
			t.Fatal("pre-refresh page 1 leaked past forceRefresh barrier")
		}
		if closes.Load() != 0 {
			t.Fatalf("refreshed cursor was evicted by pre-refresh commit: closes=%d", closes.Load())
		}
		store.Close()
	})

	t.Run("failed forceRefresh preserves cache cursor and prunes idle metadata", func(t *testing.T) {
		store := NewStore(DefaultMaxDirs, DefaultMaxBytes, DefaultMaxCursors)
		c1 := &stubCursor{}
		tok1, _, _ := store.BeginFetch(dir, 0, false)
		b1 := makeBatch(t, tok1, pages1[:1])
		if kept, err := store.CommitFetch(ctx, &tok1, &b1, c1, nil, DefaultMaxBytes); err != nil || !kept {
			t.Fatalf("initial commit = (%v, %v)", kept, err)
		}

		tokFail, gotC, _ := store.BeginFetch(dir, 0, true)
		if gotC != nil {
			t.Fatal("forceRefresh must not check out parked cursor")
		}
		store.AbortFetch(&tokFail)

		if _, ok := store.Get(dir, 0); !ok {
			t.Fatal("failed forceRefresh cleared cached page")
		}
		tokNext, gotNext, idxNext := store.BeginFetch(dir, 1, false)
		if gotNext != c1 || idxNext != 1 {
			t.Fatalf("failed forceRefresh dropped parked cursor: (%v, %d)", gotNext, idxNext)
		}
		store.AbortFetch(&tokNext)

		// Evicting/aborted transient dir leaves zero leaked dirState entries.
		var tmpDir catalog.DirectoryID
		tmpDir[0] = 0x99
		tokTmp, _, _ := store.BeginFetch(tmpDir, 0, false)
		store.AbortFetch(&tokTmp)
		store.mu.Lock()
		_, leaked := store.dirs[tmpDir]
		store.mu.Unlock()
		if leaked {
			t.Fatal("aborted idle directory metadata leaked in Store.dirs")
		}
		store.Close()
	})
}

func TestStoreConcurrentStressNoRaceOrLeak(t *testing.T) {
	store := NewStore(4, DefaultMaxBytes, 2)
	prefetch := newFakePrefetchSink()
	var opened, closed atomic.Int64

	var dirs [6]catalog.DirectoryID
	var gens [3]catalog.DirectoryGeneration
	for i := range gens {
		gens[i][0] = byte(i + 1)
	}
	pagesByDirGen := make([][][]catalog.CatalogPage, len(dirs))
	for d := range dirs {
		dirs[d][0] = byte(d + 1)
		pagesByDirGen[d] = make([][]catalog.CatalogPage, len(gens))
		for g := range gens {
			pagesByDirGen[d][g] = makePages(t, dirs[d], gens[g], 4)
		}
	}

	var wg sync.WaitGroup
	for worker := range 8 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for step := range 40 {
				d := (id + step) % len(dirs)
				g := (id/2 + step/5) % len(gens)
				pageIdx := uint32(step % 4)
				force := step%7 == 0
				dir := dirs[d]
				pages := pagesByDirGen[d][g]

				store.Get(dir, pageIdx)
				tok, cur, curIdx := store.BeginFetch(dir, pageIdx, force)
				if cur == nil {
					opened.Add(1)
					cur = &stubCursor{onClose: func() { closed.Add(1) }}
					curIdx = 0
				}
				ctx := context.Background()
				if step%11 == 0 {
					cctx, cancel := context.WithCancel(ctx)
					cancel()
					ctx = cctx
				}
				if step%13 == 0 {
					store.AbortFetch(&tok)
					_ = cur.Close()
					continue
				}
				if curIdx > pageIdx {
					curIdx = 0
				}
				batch, appendErr := appendBatch(tok, pages[curIdx:pageIdx+1])
				if appendErr != nil {
					store.AbortFetch(&tok)
					_ = cur.Close()
					continue
				}
				kept, _ := store.CommitFetch(ctx, &tok, &batch, cur, prefetch, DefaultMaxBytes)
				if !kept {
					_ = cur.Close()
				}
			}
		}(worker)
	}
	wg.Wait()
	store.Close()

	if opened.Load() != closed.Load() {
		t.Fatalf("cursor leak under concurrent stress: opened=%d closed=%d", opened.Load(), closed.Load())
	}
}

func TestStoreSeedPageContracts(t *testing.T) {
	ctx := context.Background()
	var dir catalog.DirectoryID
	dir[0] = 0x71
	var gen1, gen2 catalog.DirectoryGeneration
	gen1[0], gen2[0] = 0x01, 0x02

	singleG1 := testCatalogPage(t, dir, gen1, 0, 1, catalog.PageCommitment{})
	singleG2 := testCatalogPage(t, dir, gen2, 0, 1, catalog.PageCommitment{})
	multi := makePages(t, dir, gen1, 2)

	if (*Store)(nil).SeedPage(singleG1) {
		t.Fatal("nil store accepted SeedPage")
	}

	store := NewStore(DefaultMaxDirs, DefaultMaxBytes, DefaultMaxCursors)
	if store.SeedPage(catalog.CatalogPage{}) {
		t.Fatal("zero page accepted by SeedPage")
	}
	if store.SeedPage(multi[0]) {
		t.Fatal("non-terminal multi-page accepted by SeedPage")
	}
	if store.SeedPage(multi[1]) {
		t.Fatal("non-zero pageIndex accepted by SeedPage")
	}

	// Rejects seeding when the page exceeds the configured byte budget and leaks no metadata.
	tinyStore := NewStore(DefaultMaxDirs, singleG1.EstimatedMemoryBytes()-1, DefaultMaxCursors)
	if tinyStore.SeedPage(singleG1) {
		t.Fatal("SeedPage succeeded despite exceeding maxBytes")
	}
	tinyStore.mu.Lock()
	_, leaked := tinyStore.dirs[dir]
	tinyStore.mu.Unlock()
	if leaked || tinyStore.DirCount() != 0 {
		t.Fatalf("budget-rejected SeedPage leaked metadata: leaked=%v dirCount=%d", leaked, tinyStore.DirCount())
	}

	// Refuses to clobber a directory that already has an active fetch.
	activeStore := NewStore(DefaultMaxDirs, DefaultMaxBytes, DefaultMaxCursors)
	tokActive, _, _ := activeStore.BeginFetch(dir, 0, false)
	if activeStore.SeedPage(singleG1) {
		t.Fatal("SeedPage clobbered directory with an active fetch")
	}
	activeStore.AbortFetch(&tokActive)

	// Happy path: seeds once, refuses second seed, and yields to subsequent forceRefresh.
	if !store.SeedPage(singleG1) {
		t.Fatal("SeedPage failed on fresh store")
	}
	if store.SeedPage(singleG2) {
		t.Fatal("SeedPage overwrote already-seeded directory")
	}
	got, ok := store.Get(dir, 0)
	if !ok || got.Generation() != gen1 {
		t.Fatalf("Get after SeedPage = (%v, %x), want gen1", ok, got.Generation())
	}

	tokRefresh, _, _ := store.BeginFetch(dir, 0, true)
	bRefresh := makeBatch(t, tokRefresh, []catalog.CatalogPage{singleG2})
	if _, err := store.CommitFetch(ctx, &tokRefresh, &bRefresh, nil, nil, DefaultMaxBytes); err != nil {
		t.Fatalf("forceRefresh CommitFetch: %v", err)
	}
	gotRefreshed, ok := store.Get(dir, 0)
	if !ok || gotRefreshed.Generation() != gen2 {
		t.Fatalf("Get after forceRefresh = (%v, %x), want gen2", ok, gotRefreshed.Generation())
	}

	store.Close()
	if store.SeedPage(singleG1) {
		t.Fatal("closed store accepted SeedPage")
	}
}

func TestStoreRejectsSameGenerationEquivocationAndProtectsPrefetch(t *testing.T) {
	ctx := context.Background()
	var dir catalog.DirectoryID
	dir[0] = 0x77
	var gen1 catalog.DirectoryGeneration
	gen1[0] = 0x51

	forkA := makePagesWithOptions(t, dir, gen1, 3, 64, 0)
	forkB := makePagesWithOptions(t, dir, gen1, 3, 128, 0)
	mutatedPageCount := makePagesWithOptions(t, dir, gen1, 1, 64, 0)
	mutatedOmitted := makePagesWithOptions(t, dir, gen1, 3, 64, 2)

	t.Run("rejects fork splice and metadata mutations across LRU eviction without mutating cache or cursor", func(t *testing.T) {
		store := NewStore(DefaultMaxDirs, forkA[0].EstimatedMemoryBytes(), DefaultMaxCursors)
		prefetch := newFakePrefetchSink()
		var closes atomic.Int64
		c1 := &stubCursor{onClose: func() { closes.Add(1) }}

		// 1-page window: committing pages 0..1 evicts page 0 while retaining page 1 and cursor@2.
		tok1, _, _ := store.BeginFetch(dir, 1, false)
		b1 := makeBatch(t, tok1, forkA[:2])
		if kept, err := store.CommitFetch(ctx, &tok1, &b1, c1, prefetch, DefaultMaxBytes); err != nil || !kept {
			t.Fatalf("seed forkA[:2] = (%v, %v)", kept, err)
		}
		if _, ok := store.Get(dir, 0); ok {
			t.Fatal("expected page 0 evicted from 1-page window")
		}

		// Rewind to evicted page 0 with fork B, mutated pageCount (even with forceRefresh), or mutated omittedCount.
		for _, tc := range []struct {
			name         string
			pages        []catalog.CatalogPage
			forceRefresh bool
		}{
			{"fork-splice", forkB[:1], false},
			{"page-count-mutation", mutatedPageCount[:1], false},
			{"page-count-mutation-force-refresh", mutatedPageCount[:1], true},
			{"omitted-count-mutation", mutatedOmitted[:1], false},
		} {
			tok, _, _ := store.BeginFetch(dir, 0, tc.forceRefresh)
			b, err := appendBatch(tok, tc.pages)
			if err != nil {
				store.AbortFetch(&tok)
				if !errors.Is(err, catalog.ErrPageSequence) {
					t.Fatalf("%s: appendBatch err = %v, want ErrPageSequence", tc.name, err)
				}
				continue
			}
			kept, err := store.CommitFetch(ctx, &tok, &b, &stubCursor{}, prefetch, DefaultMaxBytes)
			if !errors.Is(err, catalog.ErrPageSequence) || kept {
				t.Fatalf("%s: CommitFetch = (%v, %v), want (false, ErrPageSequence)", tc.name, kept, err)
			}
		}

		// Fork A page 1 and parked cursor@2 remain intact and untouched.
		got1, ok := store.Get(dir, 1)
		if !ok || got1.Commitment() != forkA[1].Commitment() {
			t.Fatalf("forkA page 1 disturbed: ok=%v", ok)
		}
		if closes.Load() != 0 || prefetch.records != 0 {
			t.Fatalf("unexpected side effects: closes=%d prefetchRecords=%d", closes.Load(), prefetch.records)
		}
		tokNext, gotC, idx := store.BeginFetch(dir, 2, false)
		if gotC != c1 || idx != 2 {
			t.Fatalf("parked cursor@2 lost: (%v, %d)", gotC, idx)
		}
		store.AbortFetch(&tokNext)
		store.Close()
	})

	t.Run("rejects concurrent same-generation fork splice before poisoning RecordPrefetchedDirectory", func(t *testing.T) {
		store := NewStore(DefaultMaxDirs, DefaultMaxBytes, DefaultMaxCursors)
		prefetch := newFakePrefetchSink()

		// Seed page 0 (fork A) + cursor@1.
		c1 := &stubCursor{}
		tok0, _, _ := store.BeginFetch(dir, 0, false)
		b0 := makeBatch(t, tok0, forkA[:1])
		if kept, err := store.CommitFetch(ctx, &tok0, &b0, c1, prefetch, DefaultMaxBytes); err != nil || !kept {
			t.Fatalf("seed page 0 = (%v, %v)", kept, err)
		}
		// R1 checks out cursor@1 to advance to terminal page 2 (fork A).
		tokR1, checkedOut, nextIdx := store.BeginFetch(dir, 2, false)
		if checkedOut != c1 || nextIdx != 1 {
			t.Fatalf("R1 checkout = (%v, %d)", checkedOut, nextIdx)
		}
		// Concurrent R2 misses cache on page 1, opens fresh cursor, and receives fork B [P0B, P1B].
		tokR2, _, _ := store.BeginFetch(dir, 1, false)
		bR2 := makeBatch(t, tokR2, forkB[:2])
		if kept, err := store.CommitFetch(ctx, &tokR2, &bR2, &stubCursor{}, prefetch, DefaultMaxBytes); !errors.Is(err, catalog.ErrPageSequence) || kept {
			t.Fatalf("fork B R2 CommitFetch = (%v, %v), want (false, ErrPageSequence)", kept, err)
		}
		// Honest R1 completes fork A [P1A, P2A] and records an unbroken chain into prefetch.
		bR1 := makeBatch(t, tokR1, forkA[1:3])
		if kept, err := store.CommitFetch(ctx, &tokR1, &bR1, nil, prefetch, DefaultMaxBytes); err != nil || kept {
			t.Fatalf("honest fork A R1 CommitFetch = (%v, %v)", kept, err)
		}
		recorded := prefetch.dirs[dir]
		if len(recorded) != 3 || recorded[0].Commitment() != forkA[0].Commitment() || recorded[2].Commitment() != forkA[2].Commitment() {
			t.Fatalf("unexpected prefetched chain: len=%d", len(recorded))
		}
		store.Close()
	})

	t.Run("rejects same-generation page 0 equivocation when only parked cursor survives page eviction", func(t *testing.T) {
		var otherDir catalog.DirectoryID
		otherDir[0] = 0x78
		otherPages := makePages(t, otherDir, gen1, 1)

		store := NewStore(1, DefaultMaxBytes, DefaultMaxCursors)
		c1 := &stubCursor{}
		tok0, _, _ := store.BeginFetch(dir, 0, false)
		b0 := makeBatch(t, tok0, forkA[:1])
		if kept, err := store.CommitFetch(ctx, &tok0, &b0, c1, nil, DefaultMaxBytes); err != nil || !kept {
			t.Fatalf("seed page 0 = (%v, %v)", kept, err)
		}
		// Evict dir's page cache slot via otherDir while keeping dir's parked cursor@1 alive.
		tokOther, _, _ := store.BeginFetch(otherDir, 0, false)
		bOther := makeBatch(t, tokOther, otherPages)
		if _, err := store.CommitFetch(ctx, &tokOther, &bOther, nil, nil, DefaultMaxBytes); err != nil {
			t.Fatalf("otherDir commit: %v", err)
		}
		if _, ok := store.Get(dir, 0); ok {
			t.Fatal("expected dir page 0 evicted by maxDirs=1")
		}

		tokFork, _, _ := store.BeginFetch(dir, 0, false)
		bFork := makeBatch(t, tokFork, forkB[:1])
		if kept, err := store.CommitFetch(ctx, &tokFork, &bFork, &stubCursor{}, nil, DefaultMaxBytes); !errors.Is(err, catalog.ErrPageSequence) || kept {
			t.Fatalf("cursor-only fork B page 0 = (%v, %v), want (false, ErrPageSequence)", kept, err)
		}
		store.Close()
	})
}

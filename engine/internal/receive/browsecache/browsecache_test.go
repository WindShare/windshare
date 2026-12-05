package browsecache

import (
	"context"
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

func testCatalogPage(
	t *testing.T,
	dir catalog.DirectoryID,
	gen catalog.DirectoryGeneration,
	index, count uint32,
	prev catalog.PageCommitment,
) catalog.CatalogPage {
	t.Helper()
	var share catalog.ShareInstance
	share[0] = 0x42
	var fileID catalog.FileID
	fileID[0] = dir[0]
	fileID[1] = byte(index + 1)
	entry, err := catalog.NewFileEntry(fileID, "item.bin", 64, catalog.ModifiedTime{})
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
	})
	if err != nil {
		t.Fatalf("NewCatalogPage: %v", err)
	}
	return page
}

func TestPageCacheLRUWindowAndCloseRejectsLateWrites(t *testing.T) {
	var gen catalog.DirectoryGeneration
	gen[0] = 1

	// Directory-level LRU cap evicts the oldest directory.
	cache := NewPageCache(2, DefaultMaxBytes)
	var dir1, dir2, dir3 catalog.DirectoryID
	dir1[0], dir2[0], dir3[0] = 1, 2, 3
	p1 := testCatalogPage(t, dir1, gen, 0, 1, catalog.PageCommitment{})
	p2 := testCatalogPage(t, dir2, gen, 0, 1, catalog.PageCommitment{})
	p3 := testCatalogPage(t, dir3, gen, 0, 1, catalog.PageCommitment{})

	cache.Store(dir1, []catalog.CatalogPage{p1}, false)
	cache.Store(dir2, []catalog.CatalogPage{p2}, false)
	// Touch dir1 so dir2 becomes the LRU eviction target.
	if _, ok := cache.Get(dir1, 0); !ok {
		t.Fatal("expected dir1 cache hit")
	}
	cache.Store(dir3, []catalog.CatalogPage{p3}, false)
	if cache.DirCount() != 2 {
		t.Fatalf("DirCount = %d, want 2", cache.DirCount())
	}
	if _, ok := cache.Get(dir2, 0); ok {
		t.Fatal("expected dir2 evicted as LRU")
	}
	if _, ok := cache.Get(dir1, 0); !ok {
		t.Fatal("expected touched dir1 retained")
	}

	// Sliding page window inside one wide directory.
	var wideDir catalog.DirectoryID
	wideDir[0] = 0x20
	wide0 := testCatalogPage(t, wideDir, gen, 0, 3, catalog.PageCommitment{})
	wide1 := testCatalogPage(t, wideDir, gen, 1, 3, wide0.Commitment())
	wide2 := testCatalogPage(t, wideDir, gen, 2, 3, wide1.Commitment())
	cache.SetMaxBytes(wide0.EstimatedMemoryBytes() * 2)
	cache.Store(wideDir, []catalog.CatalogPage{wide0, wide1, wide2}, false)
	if _, ok := cache.Get(wideDir, 0); ok {
		t.Fatal("expected oldest page 0 evicted from 2-page window")
	}
	if _, ok := cache.Get(wideDir, 1); !ok {
		t.Fatal("expected page 1 retained in window")
	}
	if _, ok := cache.Get(wideDir, 2); !ok {
		t.Fatal("expected page 2 retained in window")
	}
	if _, ok := cache.CompletePages(wideDir, gen, 3, DefaultMaxBytes); ok {
		t.Fatal("incomplete evicted directory must not satisfy CompletePages")
	}

	// Close clears entries and rejects late writes.
	cache.Close()
	if cache.DirCount() != 0 {
		t.Fatalf("DirCount after Close = %d, want 0", cache.DirCount())
	}
	cache.Store(dir1, []catalog.CatalogPage{p1}, false)
	if _, ok := cache.Get(dir1, 0); ok {
		t.Fatal("late Store repopulated closed PageCache")
	}
}

func TestCursorPoolOwnershipEvictionAndClose(t *testing.T) {
	var closeCount atomic.Int64
	newCursor := func() *stubCursor {
		return &stubCursor{onClose: func() { closeCount.Add(1) }}
	}
	pool := NewCursorPool(2)
	var dir1, dir2, dir3 catalog.DirectoryID
	dir1[0], dir2[0], dir3[0] = 1, 2, 3

	c1 := newCursor()
	pool.Put(dir1, c1, 2, false)
	// Behind-target cursor stays parked; matching target checks out exclusively.
	if got, _ := pool.Take(dir1, 1); got != nil {
		t.Fatalf("Take(target < nextIndex) returned %v, want nil", got)
	}
	got, idx := pool.Take(dir1, 2)
	if got != c1 || idx != 2 {
		t.Fatalf("Take = (%v, %d), want (%v, 2)", got, idx, c1)
	}
	if again, _ := pool.Take(dir1, 2); again != nil {
		t.Fatalf("second Take returned %v, want nil", again)
	}

	// Returning an older cursor without replace closes the incoming cursor.
	pool.Put(dir1, c1, 3, false)
	pool.Put(dir1, newCursor(), 2, false)
	if closeCount.Load() != 1 {
		t.Fatalf("closeCount after stale Put = %d, want 1", closeCount.Load())
	}

	// Exceeding pool cap evicts and closes the oldest cursor outside the lock.
	pool.Put(dir2, newCursor(), 1, false)
	pool.Put(dir3, newCursor(), 1, false)
	if pool.Len() != 2 || closeCount.Load() != 2 {
		t.Fatalf("after eviction Len=%d closeCount=%d, want 2 and 2", pool.Len(), closeCount.Load())
	}

	// Close drains all cursors once and causes late Puts to close immediately.
	pool.Close()
	pool.Close()
	if closeCount.Load() != 4 {
		t.Fatalf("closeCount after Close = %d, want 4", closeCount.Load())
	}
	pool.Put(dir1, newCursor(), 4, false)
	if closeCount.Load() != 5 {
		t.Fatalf("late Put after Close did not close cursor: closeCount=%d", closeCount.Load())
	}
	if cur, idx := pool.Take(dir1, 4); cur != nil || idx != 0 {
		t.Fatalf("closed pool Take = (%v, %d), want (nil, 0)", cur, idx)
	}
}

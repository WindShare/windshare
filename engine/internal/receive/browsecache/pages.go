package browsecache

import "github.com/windshare/windshare/core/catalog"

type cachedPageEntry struct {
	page    catalog.CatalogPage
	bytes   uint64
	touched uint64
}

func (s *Store) storeBatchPagesLocked(dir *dirState, batch *FetchBatch) {
	limit := s.maxBytesLimitLocked()
	maxDirs := s.maxDirsLimitLocked()
	_ = batch.forEachRetained(func(page catalog.CatalogPage) error {
		s.storePageLocked(dir, page, limit, maxDirs)
		return nil
	})
}

func (s *Store) storePageLocked(dir *dirState, page catalog.CatalogPage, limit uint64, maxDirs int) bool {
	pageBytes := page.EstimatedMemoryBytes()
	if pageBytes == 0 || pageBytes > limit {
		return false
	}
	if !s.ensureDirCacheSlotLocked(dir, maxDirs) {
		return false
	}
	s.removePageLocked(dir, page.PageIndex())
	if !s.ensurePageByteBudgetLocked(dir, pageBytes, limit) {
		return false
	}
	s.insertPageLocked(dir, page, pageBytes)
	return true
}

func (s *Store) ensureDirCacheSlotLocked(dir *dirState, maxDirs int) bool {
	if dir.inPageCache {
		return true
	}
	for s.cachedDirs >= maxDirs {
		if !s.evictOldestOtherCachedDirLocked(dir.directory) {
			return false
		}
	}
	return true
}

func (s *Store) removePageLocked(dir *dirState, pageIndex uint32) {
	prev, exists := dir.pages[pageIndex]
	if !exists {
		return
	}
	dir.bytes -= prev.bytes
	s.cachedBytes -= prev.bytes
	delete(dir.pages, pageIndex)
	if len(dir.pages) == 0 && dir.inPageCache {
		dir.inPageCache = false
		s.cachedDirs--
	}
}

func (s *Store) ensurePageByteBudgetLocked(dir *dirState, pageBytes, limit uint64) bool {
	for s.cachedBytes > limit || pageBytes > limit-s.cachedBytes {
		if s.evictOldestOtherCachedDirLocked(dir.directory) {
			continue
		}
		// Keep a sliding window of recent pages for wide directories that
		// exceed the cache budget so backward pagination stays hot.
		if !s.evictOldestPageLocked(dir) {
			return false
		}
	}
	return true
}

func (s *Store) insertPageLocked(dir *dirState, page catalog.CatalogPage, pageBytes uint64) {
	if dir.pages == nil {
		dir.pages = make(map[uint32]cachedPageEntry)
	}
	if !dir.inPageCache {
		dir.inPageCache = true
		s.cachedDirs++
	}
	s.clock++
	dir.pageTouched = s.clock
	dir.pages[page.PageIndex()] = cachedPageEntry{
		page:    page,
		bytes:   pageBytes,
		touched: s.clock,
	}
	dir.bytes += pageBytes
	s.cachedBytes += pageBytes
}

func (s *Store) clearDirPagesLocked(dir *dirState) {
	if !dir.inPageCache {
		dir.pages = nil
		dir.bytes = 0
		return
	}
	s.cachedBytes -= dir.bytes
	dir.bytes = 0
	dir.pages = nil
	dir.inPageCache = false
	s.cachedDirs--
}

func (s *Store) completePagesLocked(
	dir *dirState,
	generation catalog.DirectoryGeneration,
	pageCount uint32,
	maxBytes uint64,
) ([]catalog.CatalogPage, bool) {
	if pageCount == 0 || maxBytes == 0 || !dir.inPageCache {
		return nil, false
	}
	if dir.generation != generation || dir.pageCount != pageCount ||
		uint32(len(dir.pages)) != pageCount || dir.bytes == 0 || dir.bytes > maxBytes {
		return nil, false
	}
	pages := make([]catalog.CatalogPage, pageCount)
	for index := range pageCount {
		cached, ok := dir.pages[index]
		if !ok {
			return nil, false
		}
		pages[index] = cached.page
	}
	// Verify full hash-chain linkage before publishing pages assembled across
	// separate browse fetches into transfer prefetch.
	if !validateCompletePageChain(dir.directory, generation, pages) {
		return nil, false
	}
	return pages, true
}

func (s *Store) maxBytesLimitLocked() uint64 {
	if s.maxBytes > 0 {
		return s.maxBytes
	}
	return DefaultMaxBytes
}

func (s *Store) maxDirsLimitLocked() int {
	if s.maxDirs > 0 {
		return s.maxDirs
	}
	return DefaultMaxDirs
}

func (s *Store) evictOldestOtherCachedDirLocked(keep catalog.DirectoryID) bool {
	var oldest *dirState
	for key, dir := range s.dirs {
		if key == keep || dir == nil || !dir.inPageCache {
			continue
		}
		if oldest == nil || dir.pageTouched < oldest.pageTouched {
			oldest = dir
		}
	}
	if oldest == nil {
		return false
	}
	s.clearDirPagesLocked(oldest)
	s.pruneDirLocked(oldest.directory)
	return true
}

func (s *Store) evictOldestPageLocked(dir *dirState) bool {
	var (
		oldestIndex uint32
		oldest      cachedPageEntry
		found       bool
	)
	for index, cached := range dir.pages {
		if !found || cached.touched < oldest.touched {
			oldestIndex = index
			oldest = cached
			found = true
		}
	}
	if !found {
		return false
	}
	s.removePageLocked(dir, oldestIndex)
	return true
}

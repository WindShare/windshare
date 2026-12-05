package browsecache

import (
	"sync"

	"github.com/windshare/windshare/core/catalog"
)

const (
	DefaultMaxDirs  = 16
	DefaultMaxBytes = uint64(2) << 20
)

type cachedPageEntry struct {
	page    catalog.CatalogPage
	bytes   uint64
	touched uint64
}

type dirCacheEntry struct {
	directory  catalog.DirectoryID
	generation catalog.DirectoryGeneration
	pageCount  uint32
	pages      map[uint32]cachedPageEntry
	bytes      uint64
	touched    uint64
}

// PageCache holds a bounded LRU cache of verified catalog pages per directory
// for backward pagination and complete-directory transfer prefetch. Its mutex
// is a leaf lock, safe for concurrent use without external synchronization.
type PageCache struct {
	mu       sync.Mutex
	entries  map[catalog.DirectoryID]*dirCacheEntry
	bytes    uint64
	maxBytes uint64
	maxDirs  int
	clock    uint64
	closed   bool
}

func NewPageCache(maxDirs int, maxBytes uint64) *PageCache {
	return &PageCache{
		entries:  make(map[catalog.DirectoryID]*dirCacheEntry),
		maxBytes: maxBytes,
		maxDirs:  maxDirs,
	}
}

func (c *PageCache) SetMaxBytes(maxBytes uint64) {
	c.mu.Lock()
	c.maxBytes = maxBytes
	c.mu.Unlock()
}

func (c *PageCache) DirCount() int {
	c.mu.Lock()
	n := len(c.entries)
	c.mu.Unlock()
	return n
}

func (c *PageCache) Get(directory catalog.DirectoryID, pageIndex uint32) (catalog.CatalogPage, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry := c.entries[directory]
	if entry == nil {
		return catalog.CatalogPage{}, false
	}
	cached, ok := entry.pages[pageIndex]
	if !ok {
		return catalog.CatalogPage{}, false
	}
	c.clock++
	entry.touched = c.clock
	cached.touched = c.clock
	entry.pages[pageIndex] = cached
	return cached.page, true
}

func (c *PageCache) Store(directory catalog.DirectoryID, pages []catalog.CatalogPage, replaceDir bool) {
	if len(pages) == 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return
	}
	if c.entries == nil {
		c.entries = make(map[catalog.DirectoryID]*dirCacheEntry)
	}
	limit := c.maxBytesLimitLocked()
	maxDirs := c.maxDirsLimitLocked()
	generation := pages[0].Generation()
	pageCount := pages[0].PageCount()
	if existing := c.entries[directory]; existing != nil {
		if replaceDir || existing.generation != generation || existing.pageCount != pageCount {
			c.bytes -= existing.bytes
			delete(c.entries, directory)
		}
	}
	for _, page := range pages {
		pageBytes := page.EstimatedMemoryBytes()
		if pageBytes == 0 || pageBytes > limit {
			continue
		}
		entry := c.entries[directory]
		if entry == nil {
			for len(c.entries) >= maxDirs {
				if !c.evictOldestOtherDirLocked(directory) {
					return
				}
			}
			entry = &dirCacheEntry{
				directory:  directory,
				generation: generation,
				pageCount:  pageCount,
				pages:      make(map[uint32]cachedPageEntry),
			}
			c.entries[directory] = entry
		}
		if prev, exists := entry.pages[page.PageIndex()]; exists {
			entry.bytes -= prev.bytes
			c.bytes -= prev.bytes
			delete(entry.pages, page.PageIndex())
		}
		for c.bytes > limit || pageBytes > limit-c.bytes {
			if c.evictOldestOtherDirLocked(directory) {
				continue
			}
			// Keep a sliding window of recent pages for wide directories that
			// exceed the cache budget so backward pagination stays hot.
			if !c.evictOldestPageLocked(entry) {
				break
			}
		}
		if c.bytes > limit || pageBytes > limit-c.bytes {
			continue
		}
		c.clock++
		entry.touched = c.clock
		entry.pages[page.PageIndex()] = cachedPageEntry{
			page:    page,
			bytes:   pageBytes,
			touched: c.clock,
		}
		entry.bytes += pageBytes
		c.bytes += pageBytes
	}
	if entry := c.entries[directory]; entry != nil && len(entry.pages) == 0 {
		delete(c.entries, directory)
	}
}

func (c *PageCache) CompletePages(
	directory catalog.DirectoryID,
	generation catalog.DirectoryGeneration,
	pageCount uint32,
	maxBytes uint64,
) ([]catalog.CatalogPage, bool) {
	if pageCount == 0 || maxBytes == 0 {
		return nil, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	entry := c.entries[directory]
	if entry == nil || entry.generation != generation || entry.pageCount != pageCount ||
		uint32(len(entry.pages)) != pageCount || entry.bytes == 0 || entry.bytes > maxBytes {
		return nil, false
	}
	pages := make([]catalog.CatalogPage, pageCount)
	for index := range pageCount {
		cached, ok := entry.pages[index]
		if !ok {
			return nil, false
		}
		pages[index] = cached.page
	}
	return pages, true
}

func (c *PageCache) Close() {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.closed = true
	c.entries = nil
	c.bytes = 0
	c.mu.Unlock()
}

func (c *PageCache) maxBytesLimitLocked() uint64 {
	if c.maxBytes > 0 {
		return c.maxBytes
	}
	return DefaultMaxBytes
}

func (c *PageCache) maxDirsLimitLocked() int {
	if c.maxDirs > 0 {
		return c.maxDirs
	}
	return DefaultMaxDirs
}

func (c *PageCache) evictOldestOtherDirLocked(keep catalog.DirectoryID) bool {
	var oldestKey catalog.DirectoryID
	var oldest *dirCacheEntry
	for key, entry := range c.entries {
		if key == keep {
			continue
		}
		if oldest == nil || entry.touched < oldest.touched {
			oldestKey = key
			oldest = entry
		}
	}
	if oldest == nil {
		return false
	}
	c.bytes -= oldest.bytes
	delete(c.entries, oldestKey)
	return true
}

func (c *PageCache) evictOldestPageLocked(entry *dirCacheEntry) bool {
	var (
		oldestIndex uint32
		oldest      cachedPageEntry
		found       bool
	)
	for index, cached := range entry.pages {
		if !found || cached.touched < oldest.touched {
			oldestIndex = index
			oldest = cached
			found = true
		}
	}
	if !found {
		return false
	}
	entry.bytes -= oldest.bytes
	c.bytes -= oldest.bytes
	delete(entry.pages, oldestIndex)
	return true
}

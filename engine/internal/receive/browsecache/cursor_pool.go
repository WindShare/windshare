package browsecache

import (
	"sync"

	"github.com/windshare/windshare/core/catalog"
)

const DefaultMaxCursors = 4

type cursorEntry struct {
	directory catalog.DirectoryID
	cursor    catalog.DirectoryPageCursor
	nextIndex uint32
	touched   uint64
}

// CursorPool retains a bounded LRU pool of idle forward-only directory cursors
// so sequential pagination stays O(1). Cursors are checked out exclusively
// before use, and every Close executes outside the pool mutex.
type CursorPool struct {
	mu         sync.Mutex
	entries    map[catalog.DirectoryID]*cursorEntry
	clock      uint64
	maxCursors int
	closed     bool
}

func NewCursorPool(maxCursors int) *CursorPool {
	return &CursorPool{
		entries:    make(map[catalog.DirectoryID]*cursorEntry),
		maxCursors: maxCursors,
	}
}

func (p *CursorPool) Len() int {
	p.mu.Lock()
	n := len(p.entries)
	p.mu.Unlock()
	return n
}

// Take checks out exclusive ownership of a cached forward cursor so concurrent
// callers never contend on one DirectoryPageCursor.
func (p *CursorPool) Take(directory catalog.DirectoryID, targetPage uint32) (catalog.DirectoryPageCursor, uint32) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed || p.entries == nil {
		return nil, 0
	}
	entry := p.entries[directory]
	if entry == nil || entry.nextIndex > targetPage {
		return nil, 0
	}
	delete(p.entries, directory)
	return entry.cursor, entry.nextIndex
}

func (p *CursorPool) Put(
	directory catalog.DirectoryID,
	cursor catalog.DirectoryPageCursor,
	nextIndex uint32,
	replace bool,
) {
	if cursor == nil {
		return
	}
	var toClose []catalog.DirectoryPageCursor
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		_ = cursor.Close()
		return
	}
	if p.entries == nil {
		p.entries = make(map[catalog.DirectoryID]*cursorEntry)
	}
	if existing := p.entries[directory]; existing != nil {
		if !replace && existing.nextIndex >= nextIndex {
			p.mu.Unlock()
			_ = cursor.Close()
			return
		}
		toClose = append(toClose, existing.cursor)
		delete(p.entries, directory)
	}
	for len(p.entries) >= p.maxCursorsLimitLocked() {
		evicted := p.evictOldestLocked()
		if evicted == nil {
			break
		}
		toClose = append(toClose, evicted)
	}
	p.clock++
	p.entries[directory] = &cursorEntry{
		directory: directory,
		cursor:    cursor,
		nextIndex: nextIndex,
		touched:   p.clock,
	}
	p.mu.Unlock()
	closeCursors(toClose)
}

func (p *CursorPool) Drop(directory catalog.DirectoryID) {
	p.mu.Lock()
	var cursor catalog.DirectoryPageCursor
	if existing := p.entries[directory]; existing != nil {
		cursor = existing.cursor
		delete(p.entries, directory)
	}
	p.mu.Unlock()
	if cursor != nil {
		_ = cursor.Close()
	}
}

func (p *CursorPool) Close() {
	if p == nil {
		return
	}
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	p.closed = true
	entries := p.entries
	p.entries = nil
	p.mu.Unlock()

	for _, entry := range entries {
		if entry != nil && entry.cursor != nil {
			_ = entry.cursor.Close()
		}
	}
}

func (p *CursorPool) maxCursorsLimitLocked() int {
	if p.maxCursors > 0 {
		return p.maxCursors
	}
	return DefaultMaxCursors
}

func (p *CursorPool) evictOldestLocked() catalog.DirectoryPageCursor {
	var oldestKey catalog.DirectoryID
	var oldest *cursorEntry
	for key, entry := range p.entries {
		if oldest == nil || entry.touched < oldest.touched {
			oldestKey = key
			oldest = entry
		}
	}
	if oldest == nil {
		return nil
	}
	delete(p.entries, oldestKey)
	return oldest.cursor
}

func closeCursors(cursors []catalog.DirectoryPageCursor) {
	for _, cursor := range cursors {
		if cursor != nil {
			_ = cursor.Close()
		}
	}
}

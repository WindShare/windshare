package browsecache

import (
	"context"
	"sync"

	"github.com/windshare/windshare/core/catalog"
)

const (
	DefaultMaxDirs    = 16
	DefaultMaxBytes   = uint64(2) << 20
	DefaultMaxCursors = 4
)

// PrefetchSink bridges complete-directory browse commits into the live transfer
// runtime's consume-once directory prefetch cache. Implementations must only
// take leaf locks and never call back into Store.
type PrefetchSink interface {
	RecordPrefetchedDirectory(catalog.DirectoryID, []catalog.CatalogPage)
	InvalidatePrefetchedDirectoryGeneration(catalog.DirectoryID, catalog.DirectoryGeneration)
}

// FetchToken ties one in-flight directory fetch to the request start sequence
// and underlying cursor observation sequence so out-of-order or canceled
// commits cannot overwrite fresher cache, cursor, or prefetch state.
type FetchToken struct {
	store        *Store
	directory    catalog.DirectoryID
	startSeq     uint64
	originSeq    uint64
	maxBytes     uint64
	forceRefresh bool
	active       bool
}

type parkedCursor struct {
	cursor         catalog.DirectoryPageCursor
	generation     catalog.DirectoryGeneration
	pageCount      uint32
	omittedCount   uint64
	nextIndex      uint32
	prevCommitment catalog.PageCommitment
	startSeq       uint64
	originSeq      uint64
	touched        uint64
}

type dirState struct {
	directory           catalog.DirectoryID
	hasGeneration       bool
	generation          catalog.DirectoryGeneration
	generationOriginSeq uint64
	lastCommitSeq       uint64
	refreshCommitSeq    uint64
	pageCount           uint32
	omittedCount        uint64
	hasPage0Commitment  bool
	page0Commitment     catalog.PageCommitment

	inPageCache bool
	pages       map[uint32]cachedPageEntry
	bytes       uint64
	pageTouched uint64

	cursor        *parkedCursor
	activeFetches int
}

// Store coordinates per-directory verified catalog pages, idle forward-only
// cursors, and transfer prefetch synchronization behind one commit boundary.
// Its mutex protects only in-memory state transitions; cursor Close calls
// always execute outside the lock.
type Store struct {
	mu          sync.Mutex
	dirs        map[catalog.DirectoryID]*dirState
	cachedDirs  int
	cachedBytes uint64
	cursorCount int
	maxDirs     int
	maxBytes    uint64
	maxCursors  int
	clock       uint64
	seq         uint64
	closed      bool
}

func NewStore(maxDirs int, maxBytes uint64, maxCursors int) *Store {
	return &Store{
		dirs:       make(map[catalog.DirectoryID]*dirState),
		maxDirs:    maxDirs,
		maxBytes:   maxBytes,
		maxCursors: maxCursors,
	}
}

func (s *Store) SetMaxBytes(maxBytes uint64) {
	s.mu.Lock()
	s.maxBytes = maxBytes
	s.mu.Unlock()
}

func (s *Store) DirCount() int {
	s.mu.Lock()
	n := s.cachedDirs
	s.mu.Unlock()
	return n
}

func (s *Store) CursorCount() int {
	s.mu.Lock()
	n := s.cursorCount
	s.mu.Unlock()
	return n
}

func (s *Store) Get(directory catalog.DirectoryID, pageIndex uint32) (catalog.CatalogPage, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return catalog.CatalogPage{}, false
	}
	dir := s.dirs[directory]
	if dir == nil || !dir.inPageCache {
		return catalog.CatalogPage{}, false
	}
	cached, ok := dir.pages[pageIndex]
	if !ok {
		return catalog.CatalogPage{}, false
	}
	s.clock++
	dir.pageTouched = s.clock
	cached.touched = s.clock
	dir.pages[pageIndex] = cached
	return cached.page, true
}

// SeedPage pre-populates a complete single-page directory snapshot (such as the
// synthetic root delivered in ServerHello) when the directory is not already
// tracked by Store. Subsequent forceRefresh fetches still replace the seeded
// entry because their sequence numbers start at 1.
func (s *Store) SeedPage(page catalog.CatalogPage) bool {
	directory := page.DirectoryID()
	if s == nil || directory.IsZero() || page.Generation().IsZero() || page.Commitment().IsZero() ||
		page.PageIndex() != 0 || page.PageCount() != 1 || !page.Terminal() {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.dirs[directory] != nil {
		return false
	}
	dir := s.ensureDirLocked(directory)
	dir.hasGeneration = true
	dir.generation = page.Generation()
	dir.pageCount = 1
	dir.omittedCount = page.OmittedCount()
	dir.hasPage0Commitment = true
	dir.page0Commitment = page.Commitment()
	s.storePageLocked(dir, page, s.maxBytesLimitLocked(), s.maxDirsLimitLocked())
	s.pruneDirLocked(directory)
	return dir.inPageCache
}

// BeginFetch registers one live fetch and exclusively checks out a reusable
// forward cursor when !forceRefresh and a parked cursor can advance to
// targetPage. A forceRefresh leaves existing cached pages, prefetch, and
// parked cursor intact until CommitFetch succeeds so failed refreshes have no
// side effects.
func (s *Store) BeginFetch(
	directory catalog.DirectoryID,
	targetPage uint32,
	forceRefresh bool,
) (FetchToken, catalog.DirectoryPageCursor, uint32) {
	s.mu.Lock()
	defer s.mu.Unlock()
	maxBytes := s.maxBytesLimitLocked()
	if s.closed {
		return FetchToken{store: s, directory: directory, maxBytes: maxBytes}, nil, 0
	}
	s.seq++
	startSeq := s.seq
	originSeq := startSeq
	dir := s.ensureDirLocked(directory)
	dir.activeFetches++

	var (
		cursor       catalog.DirectoryPageCursor
		currentIndex uint32
	)
	if !forceRefresh && dir.cursor != nil && dir.cursor.nextIndex <= targetPage {
		parked := dir.cursor
		dir.cursor = nil
		s.cursorCount--
		cursor = parked.cursor
		currentIndex = parked.nextIndex
		// Inherit the cursor's original server open sequence rather than this
		// request's startSeq so a reused older-generation cursor cannot outrank
		// a fresher live open that already observed a newer generation.
		originSeq = parked.originSeq
	}
	return FetchToken{
		store:        s,
		directory:    directory,
		startSeq:     startSeq,
		originSeq:    originSeq,
		maxBytes:     maxBytes,
		forceRefresh: forceRefresh,
		active:       true,
	}, cursor, currentIndex
}

// AbortFetch releases an uncommitted FetchToken so idle directory metadata is
// pruned once no fetches, cached pages, or parked cursors remain.
func (s *Store) AbortFetch(token *FetchToken) {
	if token == nil || !token.active {
		return
	}
	s.mu.Lock()
	s.releaseTokenLocked(token)
	s.pruneDirLocked(token.directory)
	s.mu.Unlock()
}

// CommitFetch atomically validates cancellation and freshness ordering, then
// updates cached pages, transfer prefetch, and parked cursor state from batch.
// It returns keptCursor=true only when Store took ownership of cursor;
// otherwise the caller remains responsible for closing cursor.
func (s *Store) CommitFetch(
	ctx context.Context,
	token *FetchToken,
	batch *FetchBatch,
	cursor catalog.DirectoryPageCursor,
	prefetch PrefetchSink,
	maxPrefetchBytes uint64,
) (keptCursor bool, err error) {
	var directory catalog.DirectoryID
	if token != nil && !token.directory.IsZero() {
		directory = token.directory
	} else if batch != nil && batch.HasTarget() {
		directory = batch.directory
	}

	s.mu.Lock()
	s.releaseTokenLocked(token)
	var ctxErr error
	if ctx != nil {
		ctxErr = ctx.Err()
	}
	if ctxErr != nil {
		s.pruneDirLocked(directory)
		s.mu.Unlock()
		return false, ctxErr
	}
	if s.closed || batch == nil || !batch.HasTarget() {
		s.pruneDirLocked(directory)
		s.mu.Unlock()
		return false, nil
	}

	dir := s.ensureDirLocked(directory)
	if err := validateBatchTarget(directory, batch); err != nil {
		s.pruneDirLocked(directory)
		s.mu.Unlock()
		return false, err
	}
	target := batch.target
	if err := validateSameGenerationCommit(dir, batch); err != nil {
		s.pruneDirLocked(directory)
		s.mu.Unlock()
		return false, err
	}
	if isStaleCommit(dir, token, target.Generation()) {
		s.pruneDirLocked(directory)
		s.mu.Unlock()
		return false, nil
	}

	isNewest, replacePages := applyCommitMetadata(dir, token, batch)
	if replacePages {
		s.clearDirPagesLocked(dir)
	}
	s.storeBatchPagesLocked(dir, batch)
	s.syncPrefetchLocked(dir, target, prefetch, maxPrefetchBytes)

	var toClose []catalog.DirectoryPageCursor
	if isNewest {
		keptCursor, toClose = s.updateParkedCursorLocked(dir, token, target, cursor, target.PageIndex()+1)
	}

	s.pruneDirLocked(directory)
	s.mu.Unlock()
	closeCursors(toClose)
	return keptCursor, nil
}

func (s *Store) verifyDroppedPageConsistency(directory catalog.DirectoryID, page catalog.CatalogPage) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	dir := s.dirs[directory]
	if dir == nil {
		return nil
	}
	return validateDroppedPageAgainstDir(dir, page)
}

func (s *Store) verifyDroppedRingConsistency(directory catalog.DirectoryID, batch *FetchBatch, count int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	dir := s.dirs[directory]
	if dir == nil {
		return nil
	}
	for i := range count {
		idx := (batch.ringHead + i) % len(batch.ring)
		if err := validateDroppedPageAgainstDir(dir, batch.ring[idx].page); err != nil {
			return err
		}
	}
	return nil
}

func isStaleCommit(dir *dirState, token *FetchToken, targetGen catalog.DirectoryGeneration) bool {
	if token == nil {
		return false
	}
	if token.startSeq < dir.refreshCommitSeq {
		return true
	}
	return dir.hasGeneration && dir.generation != targetGen && token.originSeq < dir.generationOriginSeq
}

func applyCommitMetadata(
	dir *dirState,
	token *FetchToken,
	batch *FetchBatch,
) (isNewest, replacePages bool) {
	target := batch.target
	targetGen := target.Generation()
	genChanged := dir.hasGeneration && dir.generation != targetGen
	firstOrNewGen := !dir.hasGeneration || genChanged
	isNewest = token == nil || firstOrNewGen || token.startSeq > dir.lastCommitSeq

	if firstOrNewGen {
		dir.hasGeneration = true
		dir.generation = targetGen
		dir.pageCount = target.PageCount()
		dir.omittedCount = target.OmittedCount()
		dir.hasPage0Commitment = false
		dir.page0Commitment = catalog.PageCommitment{}
		if token != nil {
			dir.generationOriginSeq = token.originSeq
			dir.lastCommitSeq = token.startSeq
		}
	} else if token != nil {
		if token.originSeq > dir.generationOriginSeq {
			dir.generationOriginSeq = token.originSeq
		}
		if isNewest {
			dir.lastCommitSeq = token.startSeq
		}
	}
	if batch.hasPage0 {
		dir.hasPage0Commitment = true
		dir.page0Commitment = batch.page0Commitment
	}
	if token != nil && token.forceRefresh && token.startSeq > dir.refreshCommitSeq {
		dir.refreshCommitSeq = token.startSeq
	}
	replacePages = genChanged || (token != nil && token.forceRefresh && isNewest)
	return isNewest, replacePages
}

// syncPrefetchLocked runs inside Store.mu so concurrent commits on the same
// directory cannot reorder RecordPrefetchedDirectory and
// InvalidatePrefetchedDirectoryGeneration across generations.
func (s *Store) syncPrefetchLocked(
	dir *dirState,
	target catalog.CatalogPage,
	prefetch PrefetchSink,
	maxPrefetchBytes uint64,
) {
	if prefetch == nil {
		return
	}
	targetGen := target.Generation()
	if target.Terminal() {
		if fullPages, ok := s.completePagesLocked(dir, targetGen, target.PageCount(), maxPrefetchBytes); ok {
			prefetch.RecordPrefetchedDirectory(dir.directory, fullPages)
			return
		}
	}
	prefetch.InvalidatePrefetchedDirectoryGeneration(dir.directory, targetGen)
}

func (s *Store) updateParkedCursorLocked(
	dir *dirState,
	token *FetchToken,
	target catalog.CatalogPage,
	cursor catalog.DirectoryPageCursor,
	nextIndex uint32,
) (bool, []catalog.DirectoryPageCursor) {
	if target.Terminal() {
		if prev := s.detachDirCursorLocked(dir); prev != nil {
			return false, []catalog.DirectoryPageCursor{prev}
		}
		return false, nil
	}
	if cursor == nil {
		return false, nil
	}

	var toClose []catalog.DirectoryPageCursor
	if prev := s.detachDirCursorLocked(dir); prev != nil {
		toClose = append(toClose, prev)
	}
	for s.cursorCount >= s.maxCursorsLimitLocked() {
		evicted := s.evictOldestCursorLocked()
		if evicted == nil {
			break
		}
		toClose = append(toClose, evicted)
	}
	s.clock++
	var startSeq, originSeq uint64
	if token != nil {
		startSeq = token.startSeq
		originSeq = token.originSeq
	}
	dir.cursor = &parkedCursor{
		cursor:         cursor,
		generation:     target.Generation(),
		pageCount:      target.PageCount(),
		omittedCount:   target.OmittedCount(),
		nextIndex:      nextIndex,
		prevCommitment: target.Commitment(),
		startSeq:       startSeq,
		originSeq:      originSeq,
		touched:        s.clock,
	}
	s.cursorCount++
	return true, toClose
}

func (s *Store) detachDirCursorLocked(dir *dirState) catalog.DirectoryPageCursor {
	if dir.cursor == nil {
		return nil
	}
	detached := dir.cursor.cursor
	dir.cursor = nil
	s.cursorCount--
	return detached
}

func (s *Store) Close() {
	if s == nil {
		return
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	var toClose []catalog.DirectoryPageCursor
	for _, dir := range s.dirs {
		if dir != nil && dir.cursor != nil && dir.cursor.cursor != nil {
			toClose = append(toClose, dir.cursor.cursor)
		}
	}
	s.dirs = nil
	s.cachedDirs = 0
	s.cachedBytes = 0
	s.cursorCount = 0
	s.mu.Unlock()
	closeCursors(toClose)
}

func (s *Store) ensureDirLocked(directory catalog.DirectoryID) *dirState {
	if s.dirs == nil {
		s.dirs = make(map[catalog.DirectoryID]*dirState)
	}
	dir := s.dirs[directory]
	if dir == nil {
		dir = &dirState{directory: directory}
		s.dirs[directory] = dir
	}
	return dir
}

func (s *Store) releaseTokenLocked(token *FetchToken) {
	if token == nil || !token.active {
		return
	}
	token.active = false
	if dir := s.dirs[token.directory]; dir != nil && dir.activeFetches > 0 {
		dir.activeFetches--
	}
}

func (s *Store) pruneDirLocked(directory catalog.DirectoryID) {
	dir := s.dirs[directory]
	if dir == nil || dir.activeFetches > 0 || dir.inPageCache || dir.cursor != nil {
		return
	}
	delete(s.dirs, directory)
}

func (s *Store) maxCursorsLimitLocked() int {
	if s.maxCursors > 0 {
		return s.maxCursors
	}
	return DefaultMaxCursors
}

func (s *Store) evictOldestCursorLocked() catalog.DirectoryPageCursor {
	var oldest *dirState
	for _, dir := range s.dirs {
		if dir == nil || dir.cursor == nil {
			continue
		}
		if oldest == nil || dir.cursor.touched < oldest.cursor.touched {
			oldest = dir
		}
	}
	if oldest == nil {
		return nil
	}
	evicted := s.detachDirCursorLocked(oldest)
	s.pruneDirLocked(oldest.directory)
	return evicted
}

func closeCursors(cursors []catalog.DirectoryPageCursor) {
	for _, cursor := range cursors {
		if cursor != nil {
			_ = cursor.Close()
		}
	}
}

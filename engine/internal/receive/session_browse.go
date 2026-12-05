package receive

import (
	"context"
	"sync"
	"time"

	"github.com/windshare/windshare/connectivity/relayset"
	"github.com/windshare/windshare/connectivity/v2peer/peerset"
	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/downloadmetrics"
	"github.com/windshare/windshare/core/session/receivercontinuation"
	receiversession "github.com/windshare/windshare/core/session/receiversession"
)

type browseCursorOpener interface {
	OpenDirectoryPagesLive(context.Context, catalog.DirectoryID) (catalog.DirectoryPageCursor, error)
}

type browsePrefetchSink interface {
	RecordPrefetchedDirectory(catalog.DirectoryID, []catalog.CatalogPage)
	InvalidatePrefetchedDirectoryGeneration(catalog.DirectoryID, catalog.DirectoryGeneration)
}

// continuationBrowsePrefetch resolves the live runtime at publish time so a
// mid-browse reconnection records into or invalidates the replacement runtime.
type continuationBrowsePrefetch struct {
	cont *receivercontinuation.Session
}

func (p continuationBrowsePrefetch) RecordPrefetchedDirectory(dir catalog.DirectoryID, pages []catalog.CatalogPage) {
	if runtime := p.cont.Runtime(); runtime != nil {
		runtime.RecordPrefetchedDirectory(dir, pages)
	}
}

func (p continuationBrowsePrefetch) InvalidatePrefetchedDirectoryGeneration(dir catalog.DirectoryID, generation catalog.DirectoryGeneration) {
	if runtime := p.cont.Runtime(); runtime != nil {
		runtime.InvalidatePrefetchedDirectoryGeneration(dir, generation)
	}
}

type cachedBrowsePageEntry struct {
	page    catalog.CatalogPage
	bytes   uint64
	touched uint64
}

type browseCacheEntry struct {
	directory  catalog.DirectoryID
	generation catalog.DirectoryGeneration
	pageCount  uint32
	pages      map[uint32]cachedBrowsePageEntry
	bytes      uint64
	touched    uint64
}

type browseCursorEntry struct {
	directory catalog.DirectoryID
	cursor    catalog.DirectoryPageCursor
	nextIndex uint32
	touched   uint64
}

func (s *Session) ListDirectoryPage(
	ctx context.Context,
	directory catalog.DirectoryID,
	pageIndex uint32,
	forceRefresh bool,
) (DirectoryPage, error) {
	if ctx == nil {
		return DirectoryPage{}, errInvalidRequest
	}
	cont, root, err := s.beginOperation(ctx)
	if err != nil {
		return DirectoryPage{}, err
	}
	defer s.attached.Done()

	if directory.IsZero() {
		directory = root
	}
	return s.listDirectoryPage(ctx, cont, continuationBrowsePrefetch{cont: cont}, directory, pageIndex, forceRefresh)
}

func (s *Session) listDirectoryPage(
	ctx context.Context,
	opener browseCursorOpener,
	prefetch browsePrefetchSink,
	directory catalog.DirectoryID,
	pageIndex uint32,
	forceRefresh bool,
) (DirectoryPage, error) {
	if !forceRefresh {
		if cached, ok := s.cachedBrowsePage(directory, pageIndex); ok {
			return cached, nil
		}
	}

	browseCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	stopSession := context.AfterFunc(s.lifetime, cancel)
	defer stopSession()

	// Scope session-level scan progress strictly to this browse call so concurrent
	// TransferJob subdirectory walks on the shared runtime cannot leak into browse UI.
	finishBrowseScan := s.beginBrowseScan(directory)
	defer finishBrowseScan()

	var (
		cursor       catalog.DirectoryPageCursor
		currentIndex uint32
	)
	if forceRefresh {
		s.dropBrowseCursor(directory)
	} else {
		cursor, currentIndex = s.takeBrowseCursor(directory, pageIndex)
	}
	if cursor == nil {
		// Always open live so browse never consumes the one-shot transfer
		// prefetch handoff (which would short-circuit forceRefresh or park an
		// in-memory prefetched cursor inside browseCursors).
		opened, err := opener.OpenDirectoryPagesLive(browseCtx, directory)
		if err != nil {
			return DirectoryPage{}, err
		}
		cursor = opened
		currentIndex = 0
	}
	// Never return a cursor to the cache after an error or cancellation: a
	// mid-reconnect replay failure in receivercontinuation can leave the cursor
	// out of sync with currentIndex.
	keepCursor := false
	defer func() {
		if !keepCursor && cursor != nil {
			_ = cursor.Close()
		}
	}()

	initialCap := min(uint64(pageIndex-currentIndex)+1, 16)
	fetched := make([]catalog.CatalogPage, 0, initialCap)
	var target catalog.CatalogPage
	var found bool
	for {
		page, ok, nextErr := cursor.Next(browseCtx)
		if nextErr != nil {
			return DirectoryPage{}, nextErr
		}
		if !ok {
			break
		}
		if page.PageIndex() != currentIndex {
			return DirectoryPage{}, catalog.ErrPageSequence
		}
		fetched = append(fetched, page)
		currentIndex++
		if page.PageIndex() == pageIndex {
			target = page
			found = true
			break
		}
		if page.Terminal() {
			break
		}
	}
	if !found {
		return DirectoryPage{}, catalog.ErrPageSequence
	}

	s.storeBrowsePages(directory, fetched, forceRefresh)
	s.syncBrowsePrefetch(prefetch, directory, target)
	if target.Terminal() {
		s.dropBrowseCursor(directory)
	} else {
		s.returnBrowseCursor(directory, cursor, currentIndex, forceRefresh)
		keepCursor = true
	}

	return directoryPageFromCatalog(directory, target), nil
}

func (s *Session) syncBrowsePrefetch(
	prefetch browsePrefetchSink,
	directory catalog.DirectoryID,
	target catalog.CatalogPage,
) {
	if prefetch == nil {
		return
	}
	if target.Terminal() {
		if fullPages, ok := s.completeCachedDirectoryPages(
			directory,
			target.Generation(),
			target.PageCount(),
			receiversession.MaxPrefetchedDirectoryBytes,
		); ok {
			prefetch.RecordPrefetchedDirectory(directory, fullPages)
			return
		}
	}
	prefetch.InvalidatePrefetchedDirectoryGeneration(directory, target.Generation())
}

func directoryPageFromCatalog(directory catalog.DirectoryID, page catalog.CatalogPage) DirectoryPage {
	return DirectoryPage{
		DirectoryID:  directory,
		Generation:   page.Generation(),
		PageIndex:    page.PageIndex(),
		PageCount:    page.PageCount(),
		OmittedCount: page.OmittedCount(),
		Entries:      page.Entries(),
	}
}

// ContentLease binds one attached ReceiveTask to an open Session without
// transferring ownership of the session's relay or peer lifecycle.
type ContentLease struct {
	session  *Session
	cont     *receivercontinuation.Session
	released sync.Once
	paths    *receiverContentPaths
}

func (s *Session) AcquireContent(ctx context.Context, tracker *Tracker) (*ContentLease, error) {
	if ctx == nil {
		return nil, errInvalidRequest
	}
	cont, _, err := s.beginOperation(ctx)
	if err != nil {
		return nil, err
	}
	lease := &ContentLease{session: s, cont: cont}
	s.mu.Lock()
	s.contentLeases++
	if tracker != nil {
		s.attachedTrackers[lease] = tracker
	}
	if s.contentLeases == 1 {
		s.openContentGateLocked()
		if s.activeExecution != nil && s.activeExecution.peer != nil {
			s.activeExecution.peer.SetDemand(peerset.ContentDemand)
		}
	}
	s.mu.Unlock()
	return lease, nil
}

func (s *Session) MetricsSnapshot(final bool) downloadmetrics.Snapshot {
	s.mu.Lock()
	metrics := s.metrics
	s.mu.Unlock()
	if metrics == nil {
		return downloadmetrics.Snapshot{Final: final}
	}
	return metrics.Snapshot(final)
}

func (s *Session) setAttachedPhase(phase Phase) {
	s.mu.Lock()
	trackers := make([]*Tracker, 0, len(s.attachedTrackers))
	for _, tracker := range s.attachedTrackers {
		trackers = append(trackers, tracker)
	}
	s.mu.Unlock()
	for _, tracker := range trackers {
		tracker.SetPhase(phase)
	}
}

func (l *ContentLease) Continuation() *receivercontinuation.Session { return l.cont }
func (l *ContentLease) Context() context.Context                    { return l.session.lifetime }
func (l *ContentLease) Done() <-chan struct{}                       { return l.session.lifetime.Done() }
func (l *ContentLease) Metrics() *downloadmetrics.Metrics           { return l.session.metrics }

func (l *ContentLease) BindPaths(paths *receiverContentPaths) {
	l.paths = paths
}

func (l *ContentLease) ObserveContent(ctx context.Context) ContentPath {
	s := l.session
	s.mu.Lock()
	exec := s.activeExecution
	now := time.Now
	if s.runner != nil && s.runner.clock != nil {
		now = s.runner.clock.Now
	}
	s.mu.Unlock()
	if exec == nil || exec.runtime == nil {
		return 0
	}
	if ctx.Err() != nil || exec.runtime.Stopping() {
		return 0
	}
	activity := exec.runtime.LaneSet().ContentActivity()
	if ctx.Err() != nil || exec.runtime.Stopping() {
		return 0
	}
	ts := now()
	if l.paths != nil {
		l.paths.observeContent(activity, ts)
	}
	if exec.paths != nil {
		exec.paths.observeContent(activity, ts)
	}
	path := activePathFromActivity(activity, ts)
	if path != 0 {
		s.setContentPath(path)
	}
	return path
}

func (l *ContentLease) SettlementErrors() (admissionErr, runtimeErr, connectionErr, replacementErr, peerStop, relayStop error) {
	s := l.session
	s.mu.Lock()
	activeSession := s.activeSession
	activeExecution := s.activeExecution
	replacementErr = s.replacementErr
	s.mu.Unlock()
	if activeExecution != nil && activeExecution.admission != nil {
		admissionErr = activeExecution.admission.Err()
	}
	if activeSession != nil {
		runtimeErr, connectionErr = receiverTerminationErrors(activeSession.runtime, activeSession.connection)
		if activeSession.runtime != nil && !activeSession.runtime.PathsExhausted() {
			connectionErr = nil
		}
		peerStop, relayStop = s.shareStopErrorsFor(activeSession)
	}
	return
}

func (l *ContentLease) Release() {
	if l == nil {
		return
	}
	l.released.Do(func() {
		s := l.session
		s.mu.Lock()
		delete(s.attachedTrackers, l)
		if s.contentLeases > 0 {
			s.contentLeases--
		}
		if s.contentLeases == 0 && s.activeExecution != nil && s.activeExecution.peer != nil {
			s.activeExecution.peer.SetDemand(peerset.BrowseDemand)
		}
		s.mu.Unlock()
		s.attached.Done()
	})
}

func (s *Session) beginOperation(ctx context.Context) (*receivercontinuation.Session, catalog.DirectoryID, error) {
	select {
	case <-s.ready:
	case <-ctx.Done():
		return nil, catalog.DirectoryID{}, ctx.Err()
	case <-s.lifetime.Done():
		return nil, catalog.DirectoryID{}, s.unavailableError()
	}
	s.mu.Lock()
	if s.closing || s.continuation == nil || s.state == SessionClosed || s.state == SessionStopped || s.state == SessionFailed {
		err := s.unavailableErrorLocked()
		s.mu.Unlock()
		return nil, catalog.DirectoryID{}, err
	}
	s.attached.Add(1)
	cont := s.continuation
	root := s.syntheticRoot
	s.mu.Unlock()
	return cont, root, nil
}

func (s *Session) unavailableError() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.unavailableErrorLocked()
}

func (s *Session) unavailableErrorLocked() error {
	if s.err != nil {
		return s.err
	}
	if s.shareStopped {
		return relayset.ErrReceiverShareStopped
	}
	if s.closing || s.state == SessionClosed {
		return ErrSessionClosed
	}
	return ErrSessionUnavailable
}

func (s *Session) beginBrowseScan(directory catalog.DirectoryID) func() {
	s.mu.Lock()
	if s.activeBrowses == nil {
		s.activeBrowses = make(map[catalog.DirectoryID]int)
	}
	s.activeBrowses[directory]++
	s.mu.Unlock()
	return func() {
		s.endBrowseScan(directory)
	}
}

func (s *Session) endBrowseScan(directory catalog.DirectoryID) {
	s.mu.Lock()
	if count := s.activeBrowses[directory]; count > 1 {
		s.activeBrowses[directory] = count - 1
		s.mu.Unlock()
		return
	}
	delete(s.activeBrowses, directory)
	var notify func()
	if s.scanProgress != nil && s.scanProgress.DirectoryID == directory {
		s.scanProgress = nil
		notify = s.notify
	}
	s.mu.Unlock()
	if notify != nil {
		notify()
	}
}

func (s *Session) observeCatalogScanProgress(_ context.Context, progress receiversession.CatalogScanProgress) error {
	now := time.Now()
	if s.runner != nil && s.runner.clock != nil {
		now = s.runner.clock.Now()
	}
	s.mu.Lock()
	if s.activeBrowses[progress.DirectoryID] == 0 {
		s.mu.Unlock()
		return nil
	}
	s.scanProgress = &CatalogScanProgress{
		DirectoryID:       progress.DirectoryID,
		DiscoveredEntries: progress.DiscoveredEntries,
	}
	var notify func()
	if s.lastScanNotify.IsZero() || now.Sub(s.lastScanNotify) >= scanProgressMinPeriod {
		s.lastScanNotify = now
		notify = s.notify
	}
	s.mu.Unlock()
	if notify != nil {
		notify()
	}
	return nil
}

func (s *Session) browseCacheLimitLocked() uint64 {
	if s.browseCacheMaxBytes > 0 {
		return s.browseCacheMaxBytes
	}
	return maxBrowseCacheBytes
}

func (s *Session) cachedBrowsePage(directory catalog.DirectoryID, pageIndex uint32) (DirectoryPage, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	entry := s.browseCache[directory]
	if entry == nil {
		return DirectoryPage{}, false
	}
	cached, ok := entry.pages[pageIndex]
	if !ok {
		return DirectoryPage{}, false
	}
	s.browseCacheClock++
	entry.touched = s.browseCacheClock
	cached.touched = s.browseCacheClock
	entry.pages[pageIndex] = cached
	return directoryPageFromCatalog(directory, cached.page), true
}

func (s *Session) storeBrowsePages(directory catalog.DirectoryID, pages []catalog.CatalogPage, replaceDir bool) {
	if len(pages) == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closing || s.browseCache == nil {
		return
	}
	limit := s.browseCacheLimitLocked()
	generation := pages[0].Generation()
	pageCount := pages[0].PageCount()
	if existing := s.browseCache[directory]; existing != nil {
		if replaceDir || existing.generation != generation || existing.pageCount != pageCount {
			s.browseCacheBytes -= existing.bytes
			delete(s.browseCache, directory)
		}
	}
	for _, page := range pages {
		pageBytes := page.EstimatedMemoryBytes()
		if pageBytes == 0 || pageBytes > limit {
			continue
		}
		entry := s.browseCache[directory]
		if entry == nil {
			for len(s.browseCache) >= maxBrowseCacheDirs {
				if !s.evictOldestOtherBrowseDirLocked(directory) {
					return
				}
			}
			entry = &browseCacheEntry{
				directory:  directory,
				generation: generation,
				pageCount:  pageCount,
				pages:      make(map[uint32]cachedBrowsePageEntry),
			}
			s.browseCache[directory] = entry
		}
		if prev, exists := entry.pages[page.PageIndex()]; exists {
			entry.bytes -= prev.bytes
			s.browseCacheBytes -= prev.bytes
			delete(entry.pages, page.PageIndex())
		}
		for s.browseCacheBytes > limit || pageBytes > limit-s.browseCacheBytes {
			if s.evictOldestOtherBrowseDirLocked(directory) {
				continue
			}
			// Keep a sliding window of recent pages for wide directories that
			// exceed the cache budget so backward pagination stays hot.
			if !s.evictOldestPageInEntryLocked(entry) {
				break
			}
		}
		if s.browseCacheBytes > limit || pageBytes > limit-s.browseCacheBytes {
			continue
		}
		s.browseCacheClock++
		entry.touched = s.browseCacheClock
		entry.pages[page.PageIndex()] = cachedBrowsePageEntry{
			page:    page,
			bytes:   pageBytes,
			touched: s.browseCacheClock,
		}
		entry.bytes += pageBytes
		s.browseCacheBytes += pageBytes
	}
	if entry := s.browseCache[directory]; entry != nil && len(entry.pages) == 0 {
		delete(s.browseCache, directory)
	}
}

func (s *Session) completeCachedDirectoryPages(
	directory catalog.DirectoryID,
	generation catalog.DirectoryGeneration,
	pageCount uint32,
	maxBytes uint64,
) ([]catalog.CatalogPage, bool) {
	if pageCount == 0 || maxBytes == 0 {
		return nil, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	entry := s.browseCache[directory]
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

func (s *Session) evictOldestOtherBrowseDirLocked(keep catalog.DirectoryID) bool {
	var oldestKey catalog.DirectoryID
	var oldest *browseCacheEntry
	for key, entry := range s.browseCache {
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
	s.browseCacheBytes -= oldest.bytes
	delete(s.browseCache, oldestKey)
	return true
}

func (s *Session) evictOldestPageInEntryLocked(entry *browseCacheEntry) bool {
	var (
		oldestIndex uint32
		oldest      cachedBrowsePageEntry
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
	s.browseCacheBytes -= oldest.bytes
	delete(entry.pages, oldestIndex)
	return true
}

// takeBrowseCursor checks out exclusive ownership of a cached forward cursor so
// concurrent ListDirectoryPage calls never contend on one DirectoryPageCursor.
func (s *Session) takeBrowseCursor(directory catalog.DirectoryID, targetPage uint32) (catalog.DirectoryPageCursor, uint32) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closing || s.browseCursors == nil {
		return nil, 0
	}
	entry := s.browseCursors[directory]
	if entry == nil || entry.nextIndex > targetPage {
		return nil, 0
	}
	delete(s.browseCursors, directory)
	return entry.cursor, entry.nextIndex
}

func (s *Session) returnBrowseCursor(
	directory catalog.DirectoryID,
	cursor catalog.DirectoryPageCursor,
	nextIndex uint32,
	replace bool,
) {
	if cursor == nil {
		return
	}
	var toClose []catalog.DirectoryPageCursor
	s.mu.Lock()
	if s.closing || s.browseCursors == nil {
		toClose = append(toClose, cursor)
		s.mu.Unlock()
		closeBrowseCursors(toClose)
		return
	}
	if existing := s.browseCursors[directory]; existing != nil {
		if !replace && existing.nextIndex >= nextIndex {
			toClose = append(toClose, cursor)
			s.mu.Unlock()
			closeBrowseCursors(toClose)
			return
		}
		toClose = append(toClose, existing.cursor)
		delete(s.browseCursors, directory)
	}
	for len(s.browseCursors) >= maxBrowseCursors {
		evicted := s.evictOldestBrowseCursorLocked()
		if evicted == nil {
			break
		}
		toClose = append(toClose, evicted)
	}
	s.browseCursorClock++
	s.browseCursors[directory] = &browseCursorEntry{
		directory: directory,
		cursor:    cursor,
		nextIndex: nextIndex,
		touched:   s.browseCursorClock,
	}
	s.mu.Unlock()
	closeBrowseCursors(toClose)
}

func (s *Session) dropBrowseCursor(directory catalog.DirectoryID) {
	s.mu.Lock()
	var cursor catalog.DirectoryPageCursor
	if existing := s.browseCursors[directory]; existing != nil {
		cursor = existing.cursor
		delete(s.browseCursors, directory)
	}
	s.mu.Unlock()
	if cursor != nil {
		_ = cursor.Close()
	}
}

func (s *Session) evictOldestBrowseCursorLocked() catalog.DirectoryPageCursor {
	var oldestKey catalog.DirectoryID
	var oldest *browseCursorEntry
	for key, entry := range s.browseCursors {
		if oldest == nil || entry.touched < oldest.touched {
			oldestKey = key
			oldest = entry
		}
	}
	if oldest == nil {
		return nil
	}
	delete(s.browseCursors, oldestKey)
	return oldest.cursor
}

func closeBrowseCursors(cursors []catalog.DirectoryPageCursor) {
	for _, cursor := range cursors {
		if cursor != nil {
			_ = cursor.Close()
		}
	}
}

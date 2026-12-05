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

	cursor, err := cont.OpenDirectoryPagesThrough(browseCtx, directory, pageIndex)
	if err != nil {
		return DirectoryPage{}, err
	}
	defer func() { _ = cursor.Close() }()

	pages := make([]catalog.CatalogPage, 0, pageIndex+1)
	var totalBytes uint64
	var target catalog.CatalogPage
	var found bool
	for currentIndex := uint32(0); currentIndex <= pageIndex; currentIndex++ {
		page, ok, nextErr := cursor.Next(browseCtx)
		if nextErr != nil {
			return DirectoryPage{}, nextErr
		}
		if !ok {
			break
		}
		pages = append(pages, page)
		totalBytes += page.EstimatedMemoryBytes()
		if currentIndex == pageIndex {
			target = page
			found = true
		}
		if page.Terminal() {
			break
		}
	}
	if !found {
		return DirectoryPage{}, catalog.ErrPageSequence
	}

	s.storeBrowsePages(directory, pages, totalBytes)
	if target.Terminal() && totalBytes > 0 && totalBytes <= receiversession.MaxPrefetchedDirectoryBytes {
		if runtime := cont.Runtime(); runtime != nil {
			runtime.RecordPrefetchedDirectory(directory, pages)
		}
	}

	return DirectoryPage{
		DirectoryID:  directory,
		Generation:   target.Generation(),
		PageIndex:    target.PageIndex(),
		PageCount:    target.PageCount(),
		OmittedCount: target.OmittedCount(),
		Entries:      target.Entries(),
	}, nil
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

func (s *Session) cachedBrowsePage(directory catalog.DirectoryID, pageIndex uint32) (DirectoryPage, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	entry := s.browseCache[directory]
	if entry == nil || int(pageIndex) >= len(entry.pages) {
		return DirectoryPage{}, false
	}
	s.browseCacheClock++
	entry.touched = s.browseCacheClock
	page := entry.pages[pageIndex]
	return DirectoryPage{
		DirectoryID:  directory,
		Generation:   page.Generation(),
		PageIndex:    page.PageIndex(),
		PageCount:    page.PageCount(),
		OmittedCount: page.OmittedCount(),
		Entries:      page.Entries(),
	}, true
}

func (s *Session) storeBrowsePages(directory catalog.DirectoryID, pages []catalog.CatalogPage, totalBytes uint64) {
	if len(pages) == 0 || totalBytes == 0 || totalBytes > maxBrowseCacheBytes {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closing || s.browseCache == nil {
		return
	}
	if existing := s.browseCache[directory]; existing != nil {
		s.browseCacheBytes -= existing.bytes
		delete(s.browseCache, directory)
	}
	for len(s.browseCache) >= maxBrowseCacheDirs || totalBytes > maxBrowseCacheBytes-s.browseCacheBytes {
		if !s.evictOldestBrowseEntryLocked() {
			return
		}
	}
	s.browseCacheClock++
	s.browseCache[directory] = &browseCacheEntry{
		directory:  directory,
		generation: pages[0].Generation(),
		pages:      append([]catalog.CatalogPage(nil), pages...),
		bytes:      totalBytes,
		touched:    s.browseCacheClock,
	}
	s.browseCacheBytes += totalBytes
}

func (s *Session) evictOldestBrowseEntryLocked() bool {
	var oldestKey catalog.DirectoryID
	var oldest *browseCacheEntry
	for key, entry := range s.browseCache {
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

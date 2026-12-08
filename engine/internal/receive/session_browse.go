package receive

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/windshare/windshare/connectivity/relayset"
	"github.com/windshare/windshare/connectivity/v2peer/peerset"
	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/downloadmetrics"
	"github.com/windshare/windshare/core/session/catalogflow"
	"github.com/windshare/windshare/core/session/protocolsession"
	"github.com/windshare/windshare/core/session/receivercontinuation"
	receiversession "github.com/windshare/windshare/core/session/receiversession"
	transferfault "github.com/windshare/windshare/core/transfer/fault"
	"github.com/windshare/windshare/engine/internal/receive/browsecache"
)

type browseCursorOpener interface {
	OpenDirectoryPagesLive(context.Context, catalog.DirectoryID) (catalog.DirectoryPageCursor, error)
}

type browsePrefetchSink = browsecache.PrefetchSink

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
	if err := ctx.Err(); err != nil {
		return DirectoryPage{}, err
	}
	if !forceRefresh {
		if cached, ok := s.browse.Get(directory, pageIndex); ok {
			return directoryPageFromCatalog(directory, cached), nil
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

	fetch, cursor, currentIndex := s.browse.BeginFetch(directory, pageIndex, forceRefresh)
	defer s.browse.AbortFetch(&fetch)

	if cursor == nil {
		// Always open live so browse never consumes the one-shot transfer
		// prefetch handoff (which would short-circuit forceRefresh or park an
		// in-memory prefetched cursor inside browse state).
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

	kept, commitErr := s.browse.CommitFetch(
		browseCtx,
		&fetch,
		fetched,
		target,
		cursor,
		currentIndex,
		prefetch,
		receiversession.MaxPrefetchedDirectoryBytes,
	)
	if commitErr != nil {
		return DirectoryPage{}, commitErr
	}
	keepCursor = kept

	return directoryPageFromCatalog(directory, target), nil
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

// BrowseErrorRetryable reports whether retrying the same failed directory
// browse request on this live share link can plausibly succeed.
// Authenticated non-retryable directory failures (stale, permission, collision,
// too-wide, permanent I/O, share-lifetime capacity) are permanently cached by
// CatalogStore, so re-requesting the same DirectoryID is guaranteed to fail.
func BrowseErrorRetryable(err error) bool {
	if err == nil {
		return false
	}
	if dirFailure, ok := errors.AsType[catalogflow.DirectoryFailure](err); ok {
		return dirFailure.Retryable
	}
	if remoteOp, ok := errors.AsType[receiversession.RemoteOperationError](err); ok &&
		remoteOp.Failure().Scope() == protocolsession.OperationScopeDirectory {
		return remoteOp.Failure().Retryable()
	}
	if errors.Is(err, catalog.ErrDirectoryStale) || errors.Is(err, catalog.ErrShareCapacityExceeded) {
		return false
	}
	if boundary, ok := errors.AsType[*transferfault.BoundaryError](err); ok && boundary != nil {
		if boundary.Fault().SourceChanged() {
			return false
		}
	}
	return true
}

// BrowseErrorRetryAfter extracts any retry cooldown carried by an authenticated
// retryable directory failure so callers can surface wait guidance.
func BrowseErrorRetryAfter(err error) time.Duration {
	if err == nil {
		return 0
	}
	if dirFailure, ok := errors.AsType[catalogflow.DirectoryFailure](err); ok &&
		dirFailure.Retryable && dirFailure.RetryAfter > 0 {
		return dirFailure.RetryAfter
	}
	if remoteOp, ok := errors.AsType[receiversession.RemoteOperationError](err); ok &&
		remoteOp.Failure().Scope() == protocolsession.OperationScopeDirectory &&
		remoteOp.Failure().Retryable() && remoteOp.Failure().RetryAfter() > 0 {
		return remoteOp.Failure().RetryAfter()
	}
	return 0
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
		s.syncContentDemandLocked()
	}
	s.mu.Unlock()
	return lease, nil
}

func (s *Session) openContentGateLocked() {
	if !s.contentReadyOpen {
		close(s.contentReady)
		s.contentReadyOpen = true
	}
}

func (s *Session) syncContentDemandLocked() {
	if s.contentLeases > 0 {
		s.openContentGateLocked()
		if s.activeExecution != nil && s.activeExecution.peer != nil {
			s.activeExecution.peer.SetDemand(peerset.ContentDemand)
		}
		return
	}
	if s.activeExecution != nil && s.activeExecution.peer != nil {
		s.activeExecution.peer.SetDemand(peerset.BrowseDemand)
	}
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
	if s.closing {
		s.mu.Unlock()
		return
	}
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

func (s *Session) replacementFailure() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.replacementErr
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
		if s.contentLeases == 0 {
			s.syncContentDemandLocked()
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
	if s.closing || s.continuation == nil || s.state == SessionClosed || s.state == SessionStopped || s.state == SessionFailed || s.lifetime.Err() != nil {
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
	if s.closing || s.state == SessionClosed || s.lifetime.Err() != nil {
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

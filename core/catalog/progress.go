package catalog

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
)

// ScanProgressEntryInterval matches one maximum catalog page. The first child
// is reported immediately; later milestones are coalesced so a slow receiver
// cannot turn waiting feedback into scan-wide backpressure.
const ScanProgressEntryInterval = uint64(MaxCatalogPageEntries)

// DirectoryPageCursor owns one forward-only authenticated generation walk.
// Keeping the cursor contract in catalog lets transports stream pages without
// forcing consumers to retain a DirectorySnapshot or depend on a wire adapter.
type DirectoryPageCursor interface {
	Next(context.Context) (CatalogPage, bool, error)
	Close() error
}

// PageReadMode declares how a consumer intends to drain a DirectoryPageCursor.
// Pull-on-demand callers may pause between pages (for queue backpressure, child
// recursion, or probe budgets); continuous callers drain the generation without
// pausing so transports may pipeline remaining pages within bounds.
type PageReadMode uint8

const (
	// PageReadOnDemand fetches each page strictly when Next is called.
	PageReadOnDemand PageReadMode = iota
	// PageReadContinuous indicates an uninterrupted generation walk that may
	// use bounded multi-page lookahead once page 0 establishes page count.
	PageReadContinuous
)

func (mode PageReadMode) Valid() bool {
	return mode == PageReadOnDemand || mode == PageReadContinuous
}

type ScanWork interface {
	Consume(uint64) error
}

type ScanChildSink interface {
	Add(context.Context, ScannedChild) error
}

type ScanRequest struct {
	AttemptID  ScanAttemptID
	Generation DirectoryGeneration
	Directory  NodeRecord
	Work       ScanWork
	Children   ScanChildSink
}

type ScanResult struct {
	// OmittedCount counts immediate children the source could not include in a
	// fully enumerated, stable directory before catalog-level admission. An
	// omitted directory counts once for its entire subtree. Failures that prevent
	// complete enumeration or directory identity validation must return an error.
	OmittedCount uint64
	// Omissions publishes local omission feedback and diagnostics once the caller
	// commits the scanned directory generation.
	Omissions ScanOmissionReporter
}

func (r ScanResult) PublishOmissions(additionalCount uint64, additionalSamples []SourceOmission) {
	if r.Omissions != nil {
		r.Omissions.ReportScanOmissions(additionalCount, additionalSamples)
	}
}

type DirectoryScanner interface {
	// ScanDirectory must validate the directory identity before enumeration and
	// again before returning nil. Children remain provisional until this method
	// returns, so stale, cancellation, and reparse failures cannot publish pages.
	ScanDirectory(context.Context, ScanRequest) (ScanResult, error)
}

type DirectoryScannerFunc func(context.Context, ScanRequest) (ScanResult, error)

func (f DirectoryScannerFunc) ScanDirectory(ctx context.Context, request ScanRequest) (ScanResult, error) {
	return f(ctx, request)
}

type ScanProgress struct {
	AttemptID         ScanAttemptID
	DiscoveredEntries uint64
}

type ScanProgressObserver interface {
	ObserveScanProgress(context.Context, ScanProgress) error
}

type ScanProgressObserverFunc func(context.Context, ScanProgress) error

func (observe ScanProgressObserverFunc) ObserveScanProgress(
	ctx context.Context,
	progress ScanProgress,
) error {
	if observe == nil {
		return errors.New("catalog scan progress observer is nil")
	}
	return observe(ctx, progress)
}

type ScanOptions struct {
	Retry    bool
	Progress ScanProgressObserver
}

type ScanError struct {
	cause     error
	transient bool
	cooldown  time.Duration
}

const (
	MinScanRetryCooldown     = 250 * time.Millisecond
	DefaultScanRetryCooldown = time.Second
	MaxScanRetryCooldown     = 30 * time.Second
)

func NewTransientScanError(cause error, cooldown time.Duration) error {
	if cause == nil {
		cause = errors.New("transient catalog scan failure")
	}
	switch {
	case cooldown == 0:
		cooldown = DefaultScanRetryCooldown
	case cooldown < MinScanRetryCooldown:
		cooldown = MinScanRetryCooldown
	case cooldown > MaxScanRetryCooldown:
		cooldown = MaxScanRetryCooldown
	}
	cooldown = ((cooldown + time.Millisecond - 1) / time.Millisecond) * time.Millisecond
	return &ScanError{cause: cause, transient: true, cooldown: cooldown}
}

func NewPermanentScanError(cause error) error {
	if cause == nil {
		cause = errors.New("permanent catalog scan failure")
	}
	return &ScanError{cause: cause}
}

func (e *ScanError) Error() string { return e.cause.Error() }
func (e *ScanError) Unwrap() error { return e.cause }

var ErrDirectoryStale = errors.New("catalog directory identity became stale")

var ErrScanSinkClosed = errors.New("catalog scan child sink is closed")

type DirectoryFailure struct {
	DirectoryID DirectoryID
	AttemptID   ScanAttemptID
	Kind        FailureKind
	Transient   bool
	RetryAfter  time.Duration
	cause       error
	record      DirectoryFailureRecord
}

func (e *DirectoryFailure) Error() string {
	if e.Transient {
		return fmt.Sprintf("catalog scan %x for directory %x failed transiently: %v", e.AttemptID, e.DirectoryID, e.cause)
	}
	return fmt.Sprintf("catalog scan %x for directory %x failed permanently: %v", e.AttemptID, e.DirectoryID, e.cause)
}

func (e *DirectoryFailure) Unwrap() error { return e.cause }

type scanAttempt struct {
	id         ScanAttemptID
	generation DirectoryGeneration
	directory  DirectoryID
	previous   ScanAttemptID
	ctx        context.Context
	done       chan struct{}
	cancel     context.CancelFunc
	waiters    int
	completed  bool
	committed  CommittedDirectory
	err        error
	retryable  bool
	retryAt    time.Time
	failure    *DirectoryFailure
	admission  *BudgetReservation
	resources  *attemptResourceMeter
	progress   uint64
	observers  map[*scanProgressSubscription]struct{}
}

type scanProgressSubscription struct {
	ctx      context.Context
	cancel   context.CancelCauseFunc
	observer ScanProgressObserver
	updates  chan ScanProgress
	done     chan struct{}
	close    sync.Once
}

func newScanProgressSubscription(
	parent context.Context,
	observer ScanProgressObserver,
) *scanProgressSubscription {
	if observer == nil {
		return nil
	}
	ctx, cancel := context.WithCancelCause(parent)
	subscription := &scanProgressSubscription{
		ctx: ctx, cancel: cancel, observer: observer,
		updates: make(chan ScanProgress, 1), done: make(chan struct{}),
	}
	go subscription.run()
	return subscription
}

func (subscription *scanProgressSubscription) run() {
	defer close(subscription.done)
	for {
		select {
		case <-subscription.ctx.Done():
			return
		case progress, ok := <-subscription.updates:
			if !ok {
				return
			}
			if err := subscription.observer.ObserveScanProgress(subscription.ctx, progress); err != nil {
				subscription.cancel(err)
				return
			}
		}
	}
}

// enqueueLatest is called while CatalogStore.mu excludes both publisher and
// unsubscriber races. Replacing a stale milestone preserves monotonicity while
// keeping scan work independent from one receiver's writer capacity.
func (subscription *scanProgressSubscription) enqueueLatest(progress ScanProgress) {
	if subscription == nil {
		return
	}
	select {
	case subscription.updates <- progress:
		return
	default:
	}
	select {
	case <-subscription.updates:
	default:
	}
	select {
	case subscription.updates <- progress:
	default:
	}
}

func (subscription *scanProgressSubscription) stop(drain bool, cause error) {
	if subscription == nil {
		return
	}
	subscription.close.Do(func() {
		if !drain {
			subscription.cancel(cause)
		}
		close(subscription.updates)
	})
}

func finishScanProgressSubscription(subscription *scanProgressSubscription) error {
	if subscription == nil {
		return nil
	}
	<-subscription.done
	cause := context.Cause(subscription.ctx)
	subscription.cancel(context.Canceled)
	return cause
}

func scanProgressDone(subscription *scanProgressSubscription) <-chan struct{} {
	if subscription == nil {
		return nil
	}
	return subscription.done
}

func scanProgressCause(subscription *scanProgressSubscription) error {
	if subscription == nil {
		return nil
	}
	return context.Cause(subscription.ctx)
}

func (s *CatalogStore) subscribeAttemptLocked(
	ctx context.Context,
	attempt *scanAttempt,
	observer ScanProgressObserver,
) *scanProgressSubscription {
	subscription := newScanProgressSubscription(ctx, observer)
	if subscription == nil {
		return nil
	}
	attempt.observers[subscription] = struct{}{}
	if attempt.progress > 0 {
		subscription.enqueueLatest(ScanProgress{
			AttemptID: attempt.id, DiscoveredEntries: attempt.progress,
		})
	}
	return subscription
}

func (s *CatalogStore) detachProgressLocked(
	attempt *scanAttempt,
	subscription *scanProgressSubscription,
	drain bool,
	cause error,
) {
	if subscription == nil {
		return
	}
	delete(attempt.observers, subscription)
	subscription.stop(drain, cause)
}

func (s *CatalogStore) publishAttemptProgress(attempt *scanAttempt, count uint64, force bool) {
	if count == 0 || (!force && count != 1 && count%ScanProgressEntryInterval != 0) {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || attempt.completed || s.attempts[attempt.directory] != attempt || count <= attempt.progress {
		return
	}
	attempt.progress = count
	progress := ScanProgress{AttemptID: attempt.id, DiscoveredEntries: count}
	for subscription := range attempt.observers {
		subscription.enqueueLatest(progress)
	}
}

type scanWorkMeter struct {
	store     *CatalogStore
	resources *attemptResourceMeter
}

func (m scanWorkMeter) Consume(units uint64) error {
	if units == 0 {
		return nil
	}
	m.store.mu.Lock()
	defer m.store.mu.Unlock()
	if m.store.closed {
		return ErrCatalogClosed
	}
	return m.resources.Consume(ResourceUsage{ScanWork: units})
}

type scanChildCollector struct {
	mu       sync.Mutex
	ctx      context.Context
	work     ScanWork
	sorter   *directorySorter
	count    uint64
	closed   bool
	progress func(uint64)
}

func (c *scanChildCollector) Add(ctx context.Context, child ScannedChild) error {
	if ctx == nil {
		return errors.New("catalog scan child sink requires a context")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return ErrScanSinkClosed
	}
	bound := c.ctx
	if bound == nil {
		bound = ctx
	}
	if err := bound.Err(); err != nil {
		c.mu.Unlock()
		return err
	}
	if c.count == MaxDirectoryEntries {
		c.mu.Unlock()
		return ErrPageLimit
	}
	if err := c.work.Consume(1); err != nil {
		c.mu.Unlock()
		return err
	}
	if err := c.sorter.Add(bound, child); err != nil {
		c.mu.Unlock()
		return err
	}
	c.count++
	count := c.count
	progress := c.progress
	c.mu.Unlock()
	if progress != nil {
		progress(count)
	}
	return nil
}

func (c *scanChildCollector) Close() {
	c.mu.Lock()
	c.closed = true
	c.mu.Unlock()
}

func (c *scanChildCollector) Count() uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.count
}

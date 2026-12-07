package catalogflow

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/windshare/windshare/core/catalog"
)

var ErrPageCursorState = errors.New("catalog page cursor state is invalid")

// OpenDirectoryPages creates a forward-only generation cursor configured for mode.
// PageReadOnDemand fetches each page strictly on demand; PageReadContinuous
// enables bounded lookahead pipelining once page 0 reveals the generation and
// page count. Unlike LoadDirectory, pages are verified and released incrementally
// so a protocol-wide directory never becomes one Go allocation.
func (c *Client) OpenDirectoryPages(
	ctx context.Context,
	directory catalog.DirectoryID,
	mode catalog.PageReadMode,
) (catalog.DirectoryPageCursor, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !mode.Valid() || directory.IsZero() {
		return nil, ErrInvalidRequest
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.stopped {
		return nil, ErrClientClosed
	}
	return &pageCursor{client: c, directory: directory, mode: mode}, nil
}

type pageCursor struct {
	client    *Client
	directory catalog.DirectoryID
	mode      catalog.PageReadMode

	mu       sync.Mutex
	chain    catalog.DirectoryPageChainValidator
	closed   bool
	inflight bool
	cancel   context.CancelFunc
	pipeline *pagePipeline
}

func (cursor *pageCursor) Next(ctx context.Context) (catalog.CatalogPage, bool, error) {
	if err := ctx.Err(); err != nil {
		return catalog.CatalogPage{}, false, err
	}
	cursor.mu.Lock()
	if err, done := cursor.checkNextPreconditionsLocked(); err != nil || done {
		cursor.mu.Unlock()
		return catalog.CatalogPage{}, false, err
	}
	if cursor.pipeline != nil && cursor.chain.NextPageIndex() <= cursor.pipeline.maxPageIndex {
		return cursor.nextFromPipelineLocked(ctx)
	}
	return cursor.nextDirectLocked(ctx)
}

func (cursor *pageCursor) checkNextPreconditionsLocked() (error, bool) {
	if cursor.closed {
		return ErrClientClosed, true
	}
	if cursor.inflight {
		return ErrPageCursorState, true
	}
	if cursor.chain.Terminal() {
		return nil, true
	}
	if cursor.chain.NextPageIndex() >= cursor.client.maxPages {
		return ErrClientBudget, true
	}
	return nil, false
}

func (cursor *pageCursor) nextFromPipelineLocked(ctx context.Context) (catalog.CatalogPage, bool, error) {
	pipe := cursor.pipeline
	if cursor.client.isStopped() {
		cursor.pipeline = nil
		cursor.mu.Unlock()
		pipe.stop()
		return catalog.CatalogPage{}, false, ErrClientClosed
	}
	fetchContext, cancel := context.WithCancel(ctx)
	cursor.inflight = true
	cursor.cancel = cancel
	cursor.mu.Unlock()

	verified, fetchErr := pipe.take(fetchContext)
	cancel()

	cursor.mu.Lock()
	cursor.inflight = false
	cursor.cancel = nil
	if err := cursor.resolveFetchOutcomeLocked(ctx, fetchErr); err != nil {
		stopPipe := cursor.detachPipelineLocked(pipe)
		cursor.mu.Unlock()
		stopPipeline(stopPipe)
		return catalog.CatalogPage{}, false, err
	}
	page := verified.Page
	if err := cursor.commitPageLocked(page); err != nil {
		stopPipe := cursor.detachPipelineLocked(pipe)
		cursor.mu.Unlock()
		stopPipeline(stopPipe)
		return catalog.CatalogPage{}, false, err
	}
	var stopPipe, refillPipe *pagePipeline
	if cursor.chain.Terminal() || cursor.chain.NextPageIndex() > pipe.maxPageIndex {
		stopPipe = cursor.detachPipelineLocked(pipe)
	} else if cursor.pipeline == pipe {
		refillPipe = pipe
	}
	cursor.mu.Unlock()
	if stopPipe != nil {
		stopPipe.stop()
	} else if refillPipe != nil {
		refillPipe.pump(false)
	}
	return page, true, nil
}

func (cursor *pageCursor) nextDirectLocked(ctx context.Context) (catalog.CatalogPage, bool, error) {
	nextIndex := cursor.chain.NextPageIndex()
	var generation *catalog.DirectoryGeneration
	if nextIndex > 0 {
		copied := cursor.chain.Generation()
		generation = &copied
	}
	request, err := NewListRequest(cursor.directory, generation, nextIndex)
	if err != nil {
		cursor.mu.Unlock()
		return catalog.CatalogPage{}, false, err
	}
	fetchContext, cancel := context.WithCancel(ctx)
	cursor.inflight = true
	cursor.cancel = cancel
	cursor.mu.Unlock()

	page, fetchErr := cursor.client.fetchCursorPage(fetchContext, request, cursor, cancel)
	cancel()

	cursor.mu.Lock()
	cursor.inflight = false
	cursor.cancel = nil
	if err := cursor.resolveFetchOutcomeLocked(ctx, fetchErr); err != nil {
		cursor.mu.Unlock()
		return catalog.CatalogPage{}, false, err
	}
	if err := cursor.commitPageLocked(page); err != nil {
		cursor.mu.Unlock()
		return catalog.CatalogPage{}, false, err
	}
	// In PageReadContinuous, start bounded lookahead as soon as page 0 commits so
	// caller-side entry validation overlaps the next RTT; any early abort cancels
	// at most speculativePageLimit in-flight pages.
	started := cursor.maybeStartPipelineLocked()
	cursor.mu.Unlock()
	if started != nil {
		started.pump(false)
	}
	return page, true, nil
}

// resolveFetchOutcomeLocked normalizes Client.Stop() to ErrClientClosed across
// both direct and pipelined cursor fetches so internal teardown cancellation
// never spoofs caller context cancellation while caller ctx.Err() still wins.
func (cursor *pageCursor) resolveFetchOutcomeLocked(ctx context.Context, fetchErr error) error {
	if cursor.client.isStopped() {
		if err := ctx.Err(); err != nil {
			return err
		}
		return ErrClientClosed
	}
	if fetchErr != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
		return fetchErr
	}
	if cursor.closed {
		return ErrClientClosed
	}
	return nil
}

func (cursor *pageCursor) commitPageLocked(page catalog.CatalogPage) error {
	if err := cursor.chain.AcceptPage(page); err != nil {
		return mapPageChainError(err)
	}
	return nil
}

func mapPageChainError(err error) error {
	if errors.Is(err, catalog.ErrPageSequence) {
		return fmt.Errorf("%w: %w", ErrPageConflict, err)
	}
	return err
}

func (cursor *pageCursor) maybeStartPipelineLocked() *pagePipeline {
	if cursor.chain.Terminal() || cursor.chain.NextPageIndex() != 1 || cursor.client.maxConcurrent <= 1 {
		return nil
	}
	maxIdx, ok := pipelineMaxIndex(cursor.mode, cursor.chain.PageCount(), cursor.client.maxPages)
	if !ok {
		return nil
	}
	started := cursor.client.startCursorPipeline(cursor.directory, cursor.chain.Generation(), maxIdx)
	cursor.pipeline = started
	return started
}

func (cursor *pageCursor) detachPipelineLocked(pipe *pagePipeline) *pagePipeline {
	if cursor.pipeline != pipe {
		return nil
	}
	cursor.pipeline = nil
	return pipe
}

func stopPipeline(pipe *pagePipeline) {
	if pipe != nil {
		pipe.stop()
	}
}

// Close cancels any active fetch or pipeline without waiting for transport
// workers to unwind, matching direct Next cancellation and Client.Stop. Close
// has no context so path recovery and caller aborts cannot hang on a slow
// transport; cursor pipelines never reserve Client.inflightBytes, pipeline
// workers remain bounded by pageSlots (while directory-admitted direct fetches
// stay responsive without waiting on draining pipelines), and Client.Close
// joins all remaining workers via c.loads.Wait.
func (cursor *pageCursor) Close() error {
	cursor.mu.Lock()
	if cursor.closed {
		cursor.mu.Unlock()
		return nil
	}
	cursor.closed = true
	cancel := cursor.cancel
	pipe := cursor.pipeline
	cursor.pipeline = nil
	cursor.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if pipe != nil {
		pipe.stop()
	}
	return nil
}

func (c *Client) isStopped() bool {
	c.mu.Lock()
	stopped := c.stopped
	c.mu.Unlock()
	return stopped
}

func (c *Client) fetchCursorPage(
	ctx context.Context,
	request ListRequest,
	cursor *pageCursor,
	cancel context.CancelFunc,
) (catalog.CatalogPage, error) {
	if err := c.beginCursorFetch(cursor, cancel); err != nil {
		return catalog.CatalogPage{}, err
	}
	defer c.endCursorFetch(cursor)

	verified, _, err := c.fetchAndVerifyPage(ctx, c.transport, c.verifier, request, false)
	if err != nil {
		return catalog.CatalogPage{}, err
	}
	if verified.Failure != nil {
		return catalog.CatalogPage{}, *verified.Failure
	}
	return verified.Page, nil
}

func (c *Client) beginCursorFetch(cursor *pageCursor, cancel context.CancelFunc) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.stopped {
		return ErrClientClosed
	}
	if len(c.inflight)+c.activeCursorFetches >= c.maxConcurrent {
		return ErrClientBudget
	}
	c.activeCursorFetches++
	c.pageSlots.acquireDirect()
	c.cursorFetchCancels[cursor] = cancel
	c.loads.Add(1)
	return nil
}

func (c *Client) endCursorFetch(cursor *pageCursor) {
	c.mu.Lock()
	if !c.cleaned {
		if c.activeCursorFetches > 0 {
			c.activeCursorFetches--
		}
		delete(c.cursorFetchCancels, cursor)
		c.pageSlots.release()
	}
	c.mu.Unlock()
	c.loads.Done()
}

package catalogflow

import (
	"context"
	"fmt"
	"sync"

	"github.com/windshare/windshare/core/catalog"
)

type pagePipelineMode uint8

const (
	pagePipelineDisabled pagePipelineMode = iota
	pagePipelineFull
	pagePipelineThrough
)

// PagePipelining configures bounded sliding-window pipelining on a forward-only
// directory page cursor once page 0 reveals the generation and exact page count.
type PagePipelining struct {
	mode          pagePipelineMode
	lastPageIndex uint32
}

// PagePipeliningDisabled fetches each page strictly on demand when Next is called.
func PagePipeliningDisabled() PagePipelining { return PagePipelining{} }

// PagePipeliningFull pipelines remaining pages through the terminal page within
// the client's bounded sliding window.
func PagePipeliningFull() PagePipelining { return PagePipelining{mode: pagePipelineFull} }

// PagePipeliningThrough pipelines pages only up to lastPageIndex inclusive.
// PagePipeliningThrough(0) performs zero speculative pipelining beyond page 0.
func PagePipeliningThrough(lastPageIndex uint32) PagePipelining {
	if lastPageIndex == 0 {
		return PagePipeliningDisabled()
	}
	return PagePipelining{mode: pagePipelineThrough, lastPageIndex: lastPageIndex}
}

// PagePipeliningForMode maps a consumer PageReadMode onto its page pipelining policy.
func PagePipeliningForMode(mode catalog.PageReadMode) (PagePipelining, error) {
	switch mode {
	case catalog.PageReadOnDemand:
		return PagePipeliningDisabled(), nil
	case catalog.PageReadContinuous:
		return PagePipeliningFull(), nil
	default:
		return PagePipelining{}, ErrInvalidRequest
	}
}

func (p PagePipelining) maxIndex(pageCount, clientMaxPages uint32) (uint32, bool) {
	if pageCount <= 1 || clientMaxPages <= 1 {
		return 0, false
	}
	limit := min(pageCount, clientMaxPages) - 1
	switch p.mode {
	case pagePipelineFull:
	case pagePipelineThrough:
		limit = min(limit, p.lastPageIndex)
	default:
		return 0, false
	}
	if limit == 0 {
		return 0, false
	}
	return limit, true
}

// speculativePageLimit reserves one sender catalog worker for interactive
// primary fetches whenever maxConcurrent > 2 so a single pipelined directory
// cannot saturate all sender workers alone. At maxConcurrent == 2, reserving a
// worker would collapse the sliding window to 1 and disable pipelining.
func speculativePageLimit(maxConcurrent int) int {
	if maxConcurrent <= 2 {
		return maxConcurrent
	}
	return maxConcurrent - 1
}

// pageSlotPool is the shared two-tier page-fetch concurrency pool for one
// Client, decoupled from directory-level admission (inflight + activeCursorFetches).
//
// Primary fetches (page 0, or the head page of an actively awaited pipeline
// with zero in-flight workers) are admitted unconditionally so concurrent
// directories never deadlock or stall behind an extra RTT waiting for
// speculative lookahead. Any transient burst above limit immediately pauses
// further speculative lookahead until active fetches drop below speculativeLimit.
// Lock order: p.mu -> c.mu -> pageSlotPool.mu (leaf lock, never reverse).
type pageSlotPool struct {
	speculativeLimit int

	mu     sync.Mutex
	active int
	wake   chan struct{}
	closed bool
}

func newPageSlotPool(limit int) *pageSlotPool {
	return &pageSlotPool{
		speculativeLimit: speculativePageLimit(limit),
		wake:             make(chan struct{}),
	}
}

func (p *pageSlotPool) speculativeCap() int {
	return p.speculativeLimit
}

func (p *pageSlotPool) acquirePrimary() {
	p.mu.Lock()
	if !p.closed {
		p.active++
	}
	p.mu.Unlock()
}

func (p *pageSlotPool) tryAcquireSpeculative() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed || p.active >= p.speculativeLimit {
		return false
	}
	p.active++
	return true
}

func (p *pageSlotPool) release() {
	p.mu.Lock()
	if !p.closed && p.active > 0 {
		p.active--
		p.wakeLocked()
	}
	p.mu.Unlock()
}

func (p *pageSlotPool) wakeChan() <-chan struct{} {
	p.mu.Lock()
	ch := p.wake
	p.mu.Unlock()
	return ch
}

func (p *pageSlotPool) wakeAll() {
	p.mu.Lock()
	if !p.closed {
		p.wakeLocked()
	}
	p.mu.Unlock()
}

func (p *pageSlotPool) close() {
	p.mu.Lock()
	if !p.closed {
		p.closed = true
		p.active = 0
		if p.wake != nil {
			close(p.wake)
		}
	}
	p.mu.Unlock()
}

func (p *pageSlotPool) activeCount() int {
	p.mu.Lock()
	n := p.active
	p.mu.Unlock()
	return n
}

func (p *pageSlotPool) wakeLocked() {
	if p.wake != nil {
		close(p.wake)
		p.wake = make(chan struct{})
	}
}

type pipelineOutcome struct {
	verified VerifiedObject
	err      error
}

// pagePipeline fetches catalog pages 1..maxPageIndex ahead within a bounded
// sliding window while sharing the client's pageSlotPool across concurrent
// directories. Idle pipelines do not pin Client.activeCursorFetches.
// Lock order: p.mu -> c.mu -> pageSlotPool.mu (never reverse).
type pagePipeline struct {
	client             *Client
	directory          catalog.DirectoryID
	generation         catalog.DirectoryGeneration
	maxPageIndex       uint32
	window             int
	trackInflightBytes bool

	ctx    context.Context
	cancel context.CancelFunc
	notify chan struct{}
	wg     sync.WaitGroup

	mu               sync.Mutex
	nextDeliver      uint32
	nextDispatch     uint32
	dirInFlight      int
	ready            map[uint32]pipelineOutcome
	hasFailure       bool
	firstFailurePage uint32
	bytesUsed        uint64
	pumpErr          error
	stopped          bool
	released         bool
}

func (c *Client) startLoadPipeline(
	ctx context.Context,
	directory catalog.DirectoryID,
	generation catalog.DirectoryGeneration,
	maxPageIndex uint32,
) (*pagePipeline, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.stopped {
		return nil, ErrClientClosed
	}
	pipeCtx, pipeCancel := context.WithCancel(ctx)
	pipeline := newPagePipeline(c, pipeCtx, pipeCancel, directory, generation, maxPageIndex, true)
	c.pipelineCancels[pipeline] = pipeCancel
	return pipeline, nil
}

func (c *Client) startCursorPipeline(
	directory catalog.DirectoryID,
	generation catalog.DirectoryGeneration,
	maxPageIndex uint32,
) *pagePipeline {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.stopped {
		return nil
	}
	pipeCtx, pipeCancel := context.WithCancel(context.Background())
	pipeline := newPagePipeline(c, pipeCtx, pipeCancel, directory, generation, maxPageIndex, false)
	c.pipelineCancels[pipeline] = pipeCancel
	return pipeline
}

func newPagePipeline(
	c *Client,
	ctx context.Context,
	cancel context.CancelFunc,
	directory catalog.DirectoryID,
	generation catalog.DirectoryGeneration,
	maxPageIndex uint32,
	trackInflightBytes bool,
) *pagePipeline {
	window := min(c.pageSlots.speculativeCap(), int(maxPageIndex))
	return &pagePipeline{
		client:             c,
		directory:          directory,
		generation:         generation,
		maxPageIndex:       maxPageIndex,
		window:             window,
		trackInflightBytes: trackInflightBytes,
		ctx:                ctx,
		cancel:             cancel,
		notify:             make(chan struct{}, 1),
		nextDeliver:        1,
		nextDispatch:       1,
		ready:              make(map[uint32]pipelineOutcome, window),
	}
}

func (p *pagePipeline) tryPopReady(ctx context.Context) (VerifiedObject, bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.stopped {
		if err := ctx.Err(); err != nil {
			return VerifiedObject{}, true, err
		}
		return VerifiedObject{}, true, ErrClientClosed
	}
	idx := p.nextDeliver
	if outcome, ok := p.ready[idx]; ok {
		delete(p.ready, idx)
		p.nextDeliver++
		if outcome.err != nil {
			return VerifiedObject{}, true, outcome.err
		}
		return outcome.verified, true, nil
	}
	if p.pumpErr != nil {
		return VerifiedObject{}, true, p.pumpErr
	}
	return VerifiedObject{}, false, nil
}

func (p *pagePipeline) take(ctx context.Context) (VerifiedObject, error) {
	for {
		// Deliver an already-ready page (or failure) before pumping so a failed
		// head page never dispatches doomed speculative fetches.
		if verified, done, err := p.tryPopReady(ctx); done {
			return verified, err
		}

		wake := p.client.pageSlots.wakeChan()
		wantSlot := p.pump(true)

		if verified, done, err := p.tryPopReady(ctx); done {
			return verified, err
		}

		if !wantSlot {
			wake = nil
		}
		select {
		case <-p.notify:
		case <-wake:
		case <-ctx.Done():
			return VerifiedObject{}, ctx.Err()
		case <-p.ctx.Done():
			if err := ctx.Err(); err != nil {
				return VerifiedObject{}, err
			}
			return VerifiedObject{}, p.ctx.Err()
		}
	}
}

// pump launches workers up to the bounded sliding window. When demandHead is
// true (an active consumer is blocked in take), the head page with zero
// in-flight fetches is admitted as primary so concurrent directories cannot
// starve each other. Opportunistic refills pass demandHead=false so idle
// cursors stay strictly within the shared speculative pool.
func (p *pagePipeline) pump(demandHead bool) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.stopped {
		return false
	}
	for p.nextDispatch <= p.maxPageIndex && int(p.nextDispatch-p.nextDeliver) < p.window {
		idx := p.nextDispatch
		if p.hasFailure && idx > p.firstFailurePage {
			return false
		}
		isHead := demandHead && idx == p.nextDeliver && p.dirInFlight == 0
		transport, verifier, admitted, err := p.client.admitPipelineWorker(isHead)
		if err != nil {
			if p.nextDispatch == p.nextDeliver {
				p.pumpErr = err
			}
			return false
		}
		if !admitted {
			return true
		}
		p.nextDispatch++
		p.dirInFlight++
		p.wg.Add(1)
		go p.runWorker(idx, transport, verifier)
	}
	return false
}

func (p *pagePipeline) runWorker(index uint32, transport PageTransport, verifier ObjectVerifier) {
	defer p.client.loads.Done()
	defer p.wg.Done()

	var charged uint64
	verified, err := p.fetchOne(index, transport, verifier, &charged)

	// Record local completion state before releasing the shared slot so any
	// consumer woken by pageSlots sees updated dirInFlight, ready, and failure bounds.
	p.mu.Lock()
	p.bytesUsed += charged
	p.dirInFlight--
	if !p.stopped {
		p.ready[index] = pipelineOutcome{verified: verified, err: err}
		if err != nil && (!p.hasFailure || index < p.firstFailurePage) {
			p.hasFailure = true
			p.firstFailurePage = index
		}
	}
	p.mu.Unlock()

	p.client.pageSlots.release()
	p.signalNotify()
}

func (p *pagePipeline) fetchOne(
	index uint32,
	transport PageTransport,
	verifier ObjectVerifier,
	charged *uint64,
) (VerifiedObject, error) {
	generation := p.generation
	request, err := NewListRequest(p.directory, &generation, index)
	if err != nil {
		return VerifiedObject{}, err
	}
	objectBytes, err := transport.FetchPage(p.ctx, request)
	if err != nil {
		return VerifiedObject{}, err
	}
	if len(objectBytes) == 0 || uint64(len(objectBytes)) > uint64(p.client.maxObjectBytes) {
		return VerifiedObject{}, fmt.Errorf("%w: catalog object length %d", ErrClientBudget, len(objectBytes))
	}
	if p.trackInflightBytes {
		objectCharge := uint64(len(objectBytes))
		if err := p.client.reserveInflight(objectCharge); err != nil {
			return VerifiedObject{}, ErrClientBudget
		}
		*charged += objectCharge
	}
	verified, err := verifier.Verify(p.ctx, p.client.shareInstance, request, objectBytes)
	if err != nil {
		return VerifiedObject{}, fmt.Errorf("verify catalog object: %w", err)
	}
	if err := validateVerifiedResponse(p.client.shareInstance, request, verified); err != nil {
		return VerifiedObject{}, err
	}
	if p.trackInflightBytes && verified.Failure == nil {
		pageCharge := verified.Page.EstimatedMemoryBytes()
		if err := p.client.reserveInflight(pageCharge); err != nil {
			return VerifiedObject{}, ErrClientBudget
		}
		*charged += pageCharge
	}
	return verified, nil
}

func (p *pagePipeline) signalNotify() {
	select {
	case p.notify <- struct{}{}:
	default:
	}
}

func (p *pagePipeline) stop() {
	p.mu.Lock()
	if p.stopped {
		p.mu.Unlock()
		return
	}
	p.stopped = true
	p.ready = nil
	cancel := p.cancel
	release := !p.released
	p.released = true
	p.mu.Unlock()

	cancel()
	if release {
		p.client.releasePipeline(p)
	}
}

func (p *pagePipeline) stopAndWait() uint64 {
	p.stop()
	p.wg.Wait()
	p.mu.Lock()
	total := p.bytesUsed
	p.mu.Unlock()
	return total
}

func (c *Client) admitPipelineWorker(isHead bool) (PageTransport, ObjectVerifier, bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.stopped {
		return nil, nil, false, ErrClientClosed
	}
	if isHead {
		c.pageSlots.acquirePrimary()
	} else if !c.pageSlots.tryAcquireSpeculative() {
		return nil, nil, false, nil
	}
	c.loads.Add(1)
	return c.transport, c.verifier, true, nil
}

func (c *Client) releasePipeline(p *pagePipeline) {
	c.mu.Lock()
	if !c.cleaned {
		delete(c.pipelineCancels, p)
	}
	c.mu.Unlock()
}

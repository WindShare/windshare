package catalogflow

import (
	"context"
	"sync"

	"github.com/windshare/windshare/core/catalog"
)

func pipelineMaxIndex(mode catalog.PageReadMode, pageCount, clientMaxPages uint32) (uint32, bool) {
	if mode != catalog.PageReadContinuous || pageCount <= 1 || clientMaxPages <= 1 {
		return 0, false
	}
	return min(pageCount, clientMaxPages) - 1, true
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

// pageSlotPool is the shared page-fetch concurrency pool for one Client,
// decoupled from directory-level admission.
// All mutable state is owned by Client and guarded by Client.mu (no independent
// mutex), keeping the package lock hierarchy to two levels: p.mu -> c.mu.
//
// Three admission paths separate directory-gated direct fetches from pipeline
// work without failing concurrent pipelines with ErrClientBudget:
//   - acquireDirect: used only by direct/page-0 fetches already capped at
//     <= MaxConcurrentLoads by directory admission, so interactive
//     browsing never blocks behind busy or draining pipeline workers while
//     still counting toward active so pipelines immediately back off.
//   - tryAcquirePrimary: caps actively awaited pipeline head pages at limit
//     (MaxConcurrentLoads); when full, take() waits on wake/ctx instead of
//     spawning unbounded FetchPage calls.
//   - tryAcquireSpeculative: caps lookahead at speculativeLimit (reserving one
//     slot whenever limit > 2) and yields whenever any primary pipeline head
//     is waiting so speculative refills never starve waiting directories even
//     at limit == 2.
type pageSlotPool struct {
	limit            int
	speculativeLimit int

	active         int
	primaryWaiters int
	wake           chan struct{}
	closed         bool
}

func newPageSlotPool(limit int) pageSlotPool {
	if limit < 1 {
		limit = 1
	}
	return pageSlotPool{
		limit:            limit,
		speculativeLimit: speculativePageLimit(limit),
		wake:             make(chan struct{}),
	}
}

func (p *pageSlotPool) speculativeCap() int {
	return p.speculativeLimit
}

func (p *pageSlotPool) acquireDirect() {
	if !p.closed {
		p.active++
	}
}

func (p *pageSlotPool) tryAcquirePrimary() bool {
	if p.closed || p.active >= p.limit {
		return false
	}
	p.active++
	return true
}

func (p *pageSlotPool) tryAcquireSpeculative() bool {
	if p.closed || p.primaryWaiters > 0 || p.active >= p.speculativeLimit {
		return false
	}
	p.active++
	return true
}

func (p *pageSlotPool) beginPrimaryWait() {
	if !p.closed {
		p.primaryWaiters++
	}
}

func (p *pageSlotPool) endPrimaryWait() {
	if !p.closed && p.primaryWaiters > 0 {
		p.primaryWaiters--
		if p.primaryWaiters == 0 && p.active < p.speculativeLimit {
			p.broadcastWake()
		}
	}
}

func (p *pageSlotPool) release() {
	if !p.closed && p.active > 0 {
		p.active--
		p.broadcastWake()
	}
}

func (p *pageSlotPool) wakeChan() <-chan struct{} {
	return p.wake
}

func (p *pageSlotPool) wakeAll() {
	if !p.closed {
		p.broadcastWake()
	}
}

func (p *pageSlotPool) close() {
	if !p.closed {
		p.closed = true
		p.active = 0
		p.primaryWaiters = 0
		if p.wake != nil {
			close(p.wake)
		}
	}
}

func (p *pageSlotPool) broadcastWake() {
	if p.wake != nil {
		close(p.wake)
		p.wake = make(chan struct{})
	}
}

type pipelineOutcome struct {
	verified VerifiedObject
	err      error
}

// pagePipeline fetches continuation pages 1..maxPageIndex ahead for a
// PageReadContinuous cursor within a bounded sliding window while sharing the
// client's pageSlotPool across concurrent directories. Pages are streamed
// without reserving Client.inflightBytes, stop() is non-blocking (Client.Close
// joins remaining workers via Client.loads), and idle pipelines never pin
// a directory slot.
// Lock order: p.mu -> c.mu (never reverse).
type pagePipeline struct {
	client       *Client
	directory    catalog.DirectoryID
	generation   catalog.DirectoryGeneration
	maxPageIndex uint32
	window       int

	ctx    context.Context
	cancel context.CancelFunc
	notify chan struct{}

	mu               sync.Mutex
	nextDeliver      uint32
	nextDispatch     uint32
	dirInFlight      int
	ready            map[uint32]pipelineOutcome
	hasFailure       bool
	firstFailurePage uint32
	pumpErr          error
	stopped          bool
	released         bool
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
	window := min(c.pageSlots.speculativeCap(), int(maxPageIndex))
	pipeline := &pagePipeline{
		client:       c,
		directory:    directory,
		generation:   generation,
		maxPageIndex: maxPageIndex,
		window:       window,
		ctx:          pipeCtx,
		cancel:       pipeCancel,
		notify:       make(chan struct{}, 1),
		nextDeliver:  1,
		nextDispatch: 1,
		ready:        make(map[uint32]pipelineOutcome, window),
	}
	c.pipelineCancels[pipeline] = pipeCancel
	return pipeline
}

func (p *pagePipeline) tryPopReady(ctx context.Context) (VerifiedObject, bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.stopped || p.ctx.Err() != nil {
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

type pumpWait uint8

const (
	pumpIdle pumpWait = iota
	pumpWaitSpeculative
	pumpWaitPrimary
)

func (p *pagePipeline) take(ctx context.Context) (VerifiedObject, error) {
	waitingPrimary := false
	defer func() {
		if waitingPrimary {
			p.client.endPrimaryPageWait()
		}
	}()

	for {
		// Deliver an already-ready page (or failure) before pumping so a failed
		// head page never dispatches doomed speculative fetches.
		if verified, done, err := p.tryPopReady(ctx); done {
			return verified, err
		}

		wake := p.client.pageSlotWakeChan()
		waitKind := p.pump(true)
		if waitKind == pumpWaitPrimary {
			if !waitingPrimary {
				p.client.beginPrimaryPageWait()
				waitingPrimary = true
			}
		} else if waitingPrimary {
			p.client.endPrimaryPageWait()
			waitingPrimary = false
		}

		if verified, done, err := p.tryPopReady(ctx); done {
			return verified, err
		}

		if waitKind == pumpIdle {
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
			// p.ctx is canceled only by pipeline/client teardown when ctx is still live;
			// never leak its context.Canceled as caller cancellation.
			return VerifiedObject{}, ErrClientClosed
		}
	}
}

// pump launches workers up to the bounded sliding window. When demandHead is
// true (an active consumer is blocked in take), the head page with zero
// in-flight fetches competes for a bounded primary slot (up to MaxConcurrentLoads)
// and waits via wake if full instead of bursting unboundedly. Opportunistic
// refills pass demandHead=false so idle cursors stay strictly within the
// shared speculative pool.
func (p *pagePipeline) pump(demandHead bool) pumpWait {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.stopped || p.ctx.Err() != nil {
		return pumpIdle
	}
	for p.nextDispatch <= p.maxPageIndex && int(p.nextDispatch-p.nextDeliver) < p.window {
		idx := p.nextDispatch
		if p.hasFailure && idx > p.firstFailurePage {
			return pumpIdle
		}
		isHead := demandHead && idx == p.nextDeliver && p.dirInFlight == 0
		transport, verifier, admitted, err := p.client.admitPipelineWorker(isHead)
		if err != nil {
			if p.nextDispatch == p.nextDeliver {
				p.pumpErr = err
			}
			return pumpIdle
		}
		if !admitted {
			if isHead {
				return pumpWaitPrimary
			}
			return pumpWaitSpeculative
		}
		p.nextDispatch++
		p.dirInFlight++
		go p.runWorker(idx, transport, verifier)
	}
	return pumpIdle
}

func (p *pagePipeline) runWorker(index uint32, transport PageTransport, verifier ObjectVerifier) {
	defer p.client.loads.Done()

	verified, err := p.fetchOne(index, transport, verifier)

	// Record local completion state and release the shared slot under p.mu
	// (respecting the p.mu -> c.mu lock order) so no consumer can pop the
	// completed page and observe a stale active slot count or miss freed
	// capacity on its immediate refill.
	p.mu.Lock()
	p.dirInFlight--
	if !p.stopped {
		p.ready[index] = pipelineOutcome{verified: verified, err: err}
		if err != nil && (!p.hasFailure || index < p.firstFailurePage) {
			p.hasFailure = true
			p.firstFailurePage = index
		}
	}
	p.client.releasePageSlot()
	p.mu.Unlock()

	p.signalNotify()
}

func (p *pagePipeline) fetchOne(
	index uint32,
	transport PageTransport,
	verifier ObjectVerifier,
) (VerifiedObject, error) {
	generation := p.generation
	request, err := NewListRequest(p.directory, &generation, index)
	if err != nil {
		return VerifiedObject{}, err
	}
	verified, _, err := p.client.fetchAndVerifyPage(p.ctx, transport, verifier, request, false)
	return verified, err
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

func (c *Client) acquireDirectPageSlot() {
	c.mu.Lock()
	c.pageSlots.acquireDirect()
	c.mu.Unlock()
}

func (c *Client) releasePageSlot() {
	c.mu.Lock()
	c.pageSlots.release()
	c.mu.Unlock()
}

func (c *Client) pageSlotWakeChan() <-chan struct{} {
	c.mu.Lock()
	ch := c.pageSlots.wakeChan()
	c.mu.Unlock()
	return ch
}

func (c *Client) beginPrimaryPageWait() {
	c.mu.Lock()
	c.pageSlots.beginPrimaryWait()
	c.mu.Unlock()
}

func (c *Client) endPrimaryPageWait() {
	c.mu.Lock()
	c.pageSlots.endPrimaryWait()
	c.mu.Unlock()
}

func (c *Client) admitPipelineWorker(isHead bool) (PageTransport, ObjectVerifier, bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.stopped {
		return nil, nil, false, ErrClientClosed
	}
	if isHead {
		if !c.pageSlots.tryAcquirePrimary() {
			return nil, nil, false, nil
		}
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

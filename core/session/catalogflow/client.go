package catalogflow

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/windshare/windshare/core/catalog"
)

var ErrClientClosed = errors.New("catalog client is closed")

const (
	DefaultClientCacheBytes      = uint64(16) << 20
	DefaultClientDirectories     = 4_096
	MaxConcurrentDirectoryLoads  = 4
	DirectoryFailureMemoryBytes  = 128
	CatalogLeaseClaimMemoryBytes = 64
	// MaxClientLeaseClaims keeps 16,384 claims * 64 bytes within 1 MiB even
	// when the caller configures an effectively unbounded cache.
	MaxClientLeaseClaims = 16_384
	// MaxDirectoryLeaseClaims keeps 256 claims * 64 bytes within 16 KiB so a
	// hot directory cannot monopolize the global claim budget.
	MaxDirectoryLeaseClaims = 256
)

type ClientConfig struct {
	ShareInstance        catalog.ShareInstance
	Transport            PageTransport
	Verifier             ObjectVerifier
	MaxPagesPerDirectory uint32
	MaxObjectBytes       uint32
	MaxCacheBytes        uint64
	MaxDirectories       int
	// MaxConcurrentLoads sets two related concurrency ceilings aligned with the
	// sender's per-session scan/catalog worker budget:
	//   1. Directory-level fail-fast admission for LoadDirectory, AcquireDirectory,
	//      and direct cursor fetches (PageReadOnDemand and PageReadContinuous page 0).
	//   2. Pipeline page-fetch concurrency in pageSlotPool (up to MaxConcurrentLoads
	//      workers, with speculative lookahead capped at MaxConcurrentLoads - 1 when > 2).
	//      Awaited pipeline head pages wait for a slot (honoring context cancellation)
	//      rather than failing with ErrClientBudget or spawning unbounded fetches,
	//      while directory-admitted direct/page-0 fetches count toward the pool
	//      without blocking behind pipeline workers.
	MaxConcurrentLoads      int
	MaxLeaseClaims          int
	MaxDirectoryLeaseClaims int
	Now                     func() time.Time
}

type cachedResult struct {
	directory  catalog.DirectoryID
	snapshot   catalog.DirectorySnapshot
	failure    *DirectoryFailure
	retryAt    time.Time
	bytes      uint64
	persistent bool
	leases     int
	resident   bool
}

type acquireClaim struct {
	directory catalog.DirectoryID
	entry     *cachedResult
	released  bool
	accounted bool
}

type loadCall struct {
	ctx               context.Context
	cancel            context.CancelFunc
	done              chan struct{}
	waiters           int
	persistentWaiters int
	acquireClaims     map[*acquireClaim]struct{}
	previousAttempt   catalog.ScanAttemptID
	previousResult    *cachedResult
	snapshot          catalog.DirectorySnapshot
	err               error
}

type Client struct {
	shareInstance  catalog.ShareInstance
	transport      PageTransport
	verifier       ObjectVerifier
	maxPages       uint32
	maxObjectBytes uint32
	maxCacheBytes  uint64
	maxDirectories int
	maxConcurrent  int
	now            func() time.Time

	mu                      sync.Mutex
	cache                   map[catalog.DirectoryID]*cachedResult
	inflight                map[catalog.DirectoryID]*loadCall
	residentEntries         int
	usedBytes               uint64
	inflightBytes           uint64
	leaseClaimBytes         uint64
	activeLeaseClaims       int
	leaseClaimsByDirectory  map[catalog.DirectoryID]int
	maxLeaseClaims          int
	maxDirectoryLeaseClaims int
	loads                   sync.WaitGroup
	activeCursorFetches     int
	pageSlots               *pageSlotPool
	cursorFetchCancels      map[*pageCursor]context.CancelFunc
	pipelineCancels         map[*pagePipeline]context.CancelFunc
	stopped                 bool
	cleaned                 bool
}

func maxClientLeaseClaimsForCache(cacheBytes uint64) int {
	claimsByMemory := cacheBytes / CatalogLeaseClaimMemoryBytes
	cappedClaims := min(claimsByMemory, uint64(MaxClientLeaseClaims))
	return int(cappedClaims)
}

func NewClient(config ClientConfig) (*Client, error) {
	if config.ShareInstance.IsZero() || config.Transport == nil || config.Verifier == nil {
		return nil, errors.New("catalog client requires share identity, transport, and verifier")
	}
	if config.MaxPagesPerDirectory == 0 {
		config.MaxPagesPerDirectory = catalog.MaxDirectoryEntries
	}
	if config.MaxPagesPerDirectory > catalog.MaxDirectoryEntries {
		return nil, errors.New("catalog client page budget exceeds the wire directory limit")
	}
	if config.MaxObjectBytes == 0 {
		config.MaxObjectBytes = catalog.MaxCatalogPayloadBytes
	}
	if config.MaxObjectBytes > catalog.MaxCatalogPayloadBytes {
		return nil, errors.New("catalog client object budget exceeds the wire object limit")
	}
	if config.MaxCacheBytes == 0 {
		config.MaxCacheBytes = DefaultClientCacheBytes
	}
	if config.MaxDirectories == 0 {
		config.MaxDirectories = DefaultClientDirectories
	}
	if config.MaxDirectories < 0 {
		return nil, errors.New("catalog client directory budget must be positive")
	}
	if config.MaxConcurrentLoads == 0 {
		config.MaxConcurrentLoads = MaxConcurrentDirectoryLoads
	}
	if config.MaxConcurrentLoads < 0 || config.MaxConcurrentLoads > MaxConcurrentDirectoryLoads {
		return nil, errors.New("catalog client concurrent-load budget exceeds the protocol-session scan limit")
	}
	maxClaimsByMemory := maxClientLeaseClaimsForCache(config.MaxCacheBytes)
	if config.MaxLeaseClaims == 0 {
		config.MaxLeaseClaims = maxClaimsByMemory
	}
	if config.MaxLeaseClaims < 0 || config.MaxLeaseClaims > maxClaimsByMemory {
		return nil, errors.New("catalog client lease-claim budget exceeds the cache memory limit")
	}
	if config.MaxDirectoryLeaseClaims == 0 {
		config.MaxDirectoryLeaseClaims = min(MaxDirectoryLeaseClaims, config.MaxLeaseClaims)
	}
	if config.MaxDirectoryLeaseClaims < 0 ||
		config.MaxDirectoryLeaseClaims > MaxDirectoryLeaseClaims ||
		config.MaxDirectoryLeaseClaims > config.MaxLeaseClaims {
		return nil, errors.New("catalog client per-directory lease-claim budget exceeds the client limit")
	}
	if config.Now == nil {
		config.Now = time.Now
	}
	return &Client{
		shareInstance: config.ShareInstance, transport: config.Transport, verifier: config.Verifier,
		maxPages: config.MaxPagesPerDirectory, maxObjectBytes: config.MaxObjectBytes,
		maxCacheBytes: config.MaxCacheBytes, maxDirectories: config.MaxDirectories,
		maxConcurrent: config.MaxConcurrentLoads, now: config.Now,
		cache:                   make(map[catalog.DirectoryID]*cachedResult),
		inflight:                make(map[catalog.DirectoryID]*loadCall),
		leaseClaimsByDirectory:  make(map[catalog.DirectoryID]int),
		pageSlots:               newPageSlotPool(config.MaxConcurrentLoads),
		cursorFetchCancels:      make(map[*pageCursor]context.CancelFunc),
		pipelineCancels:         make(map[*pagePipeline]context.CancelFunc),
		maxLeaseClaims:          config.MaxLeaseClaims,
		maxDirectoryLeaseClaims: config.MaxDirectoryLeaseClaims,
	}, nil
}

func (c *Client) LoadDirectory(ctx context.Context, directory catalog.DirectoryID) (catalog.DirectorySnapshot, error) {
	if err := ctx.Err(); err != nil {
		return catalog.DirectorySnapshot{}, err
	}
	if directory.IsZero() {
		return catalog.DirectorySnapshot{}, ErrInvalidRequest
	}
	c.mu.Lock()
	if c.stopped {
		c.mu.Unlock()
		return catalog.DirectorySnapshot{}, ErrClientClosed
	}
	snapshot, call, immediate, err := c.beginRequestLocked(ctx, directory, true, nil)
	c.mu.Unlock()
	if immediate {
		return snapshot, err
	}
	return c.awaitLoad(ctx, directory, call)
}

// AcquireDirectory pins the exact cached result delivered to this caller. The
// callback must be invoked even when err is a DirectoryFailure, and is safe to
// invoke more than once.
func (c *Client) AcquireDirectory(
	ctx context.Context,
	directory catalog.DirectoryID,
) (catalog.DirectorySnapshot, func(), error) {
	claim := &acquireClaim{directory: directory}
	release := func() { c.releaseAcquireClaim(claim) }
	if err := ctx.Err(); err != nil {
		claim.released = true
		return catalog.DirectorySnapshot{}, release, err
	}
	if directory.IsZero() {
		claim.released = true
		return catalog.DirectorySnapshot{}, release, ErrInvalidRequest
	}
	c.mu.Lock()
	if c.stopped {
		claim.released = true
		c.mu.Unlock()
		return catalog.DirectorySnapshot{}, release, ErrClientClosed
	}
	if !c.reserveAcquireClaimLocked(claim) {
		claim.released = true
		c.mu.Unlock()
		return catalog.DirectorySnapshot{}, release, ErrClientBudget
	}
	snapshot, call, immediate, err := c.beginRequestLocked(ctx, directory, false, claim)
	if immediate && claim.entry == nil {
		c.releaseAcquireClaimLocked(claim)
	}
	c.mu.Unlock()
	if immediate {
		return snapshot, release, err
	}
	snapshot, err = c.awaitAcquire(ctx, directory, call, claim)
	if claim.entry == nil {
		c.releaseAcquireClaim(claim)
	}
	return snapshot, release, err
}

func (c *Client) reserveAcquireClaimLocked(claim *acquireClaim) bool {
	if c.activeLeaseClaims >= c.maxLeaseClaims ||
		c.leaseClaimsByDirectory[claim.directory] >= c.maxDirectoryLeaseClaims ||
		CatalogLeaseClaimMemoryBytes > c.availableBytesLocked() {
		return false
	}
	claim.accounted = true
	c.activeLeaseClaims++
	c.leaseClaimsByDirectory[claim.directory]++
	c.leaseClaimBytes += CatalogLeaseClaimMemoryBytes
	return true
}

func (c *Client) beginRequestLocked(
	ctx context.Context,
	directory catalog.DirectoryID,
	persistent bool,
	claim *acquireClaim,
) (catalog.DirectorySnapshot, *loadCall, bool, error) {
	current := c.cache[directory]
	var previousAttempt catalog.ScanAttemptID
	if current != nil {
		if current.failure == nil || !current.failure.Retryable || c.now().Before(current.retryAt) {
			if persistent {
				current.persistent = true
			} else {
				current.leases++
				claim.entry = current
			}
			return current.snapshot, nil, true, current.loadError()
		}
		previousAttempt = current.failure.AttemptID
	}
	call := c.inflight[directory]
	if call == nil {
		if len(c.inflight)+c.activeCursorFetches >= c.maxConcurrent {
			return catalog.DirectorySnapshot{}, nil, true, ErrClientBudget
		}
		callContext, cancel := context.WithCancel(context.WithoutCancel(ctx))
		call = &loadCall{
			ctx: callContext, cancel: cancel, done: make(chan struct{}),
			previousAttempt: previousAttempt, previousResult: current,
			acquireClaims: make(map[*acquireClaim]struct{}),
		}
		c.inflight[directory] = call
		// Admission and accounting share c.mu so Close can never race Wait with
		// a late Add. The goroutine therefore belongs to the client, not its waiter.
		c.loads.Add(1)
		go c.runLoad(directory, call)
	}
	call.waiters++
	if persistent {
		call.persistentWaiters++
	} else {
		call.acquireClaims[claim] = struct{}{}
	}
	return catalog.DirectorySnapshot{}, call, false, nil
}

func (c *Client) awaitLoad(ctx context.Context, directory catalog.DirectoryID, call *loadCall) (catalog.DirectorySnapshot, error) {
	select {
	case <-call.done:
		return call.snapshot, call.err
	case <-ctx.Done():
		c.mu.Lock()
		if c.inflight[directory] != call {
			c.mu.Unlock()
			return call.snapshot, call.err
		}
		call.waiters--
		call.persistentWaiters--
		if call.waiters == 0 {
			call.cancel()
		}
		c.mu.Unlock()
		return catalog.DirectorySnapshot{}, ctx.Err()
	}
}

func (c *Client) awaitAcquire(
	ctx context.Context,
	directory catalog.DirectoryID,
	call *loadCall,
	claim *acquireClaim,
) (catalog.DirectorySnapshot, error) {
	select {
	case <-call.done:
		return call.snapshot, call.err
	case <-ctx.Done():
		c.mu.Lock()
		if c.inflight[directory] == call {
			delete(call.acquireClaims, claim)
			call.waiters--
			c.releaseAcquireClaimLocked(claim)
			if call.waiters == 0 {
				call.cancel()
			}
		} else {
			c.releaseAcquireClaimLocked(claim)
		}
		c.mu.Unlock()
		return catalog.DirectorySnapshot{}, ctx.Err()
	}
}

func (c *Client) runLoad(directory catalog.DirectoryID, call *loadCall) {
	defer c.loads.Done()
	snapshot, bytesUsed, err := c.fetchGeneration(call.ctx, directory)
	c.mu.Lock()
	c.inflightBytes -= bytesUsed
	if c.stopped {
		snapshot, err = catalog.DirectorySnapshot{}, ErrClientClosed
	} else {
		if call.waiters == 0 {
			err = context.Canceled
		}
		err = c.resolveRetryLocked(call.previousAttempt, err)
		err = c.cacheLoadResultLocked(directory, call, snapshot, bytesUsed, err)
	}
	delete(c.inflight, directory)
	call.snapshot, call.err = snapshot, err
	close(call.done)
	call.cancel()
	c.mu.Unlock()
}

func (c *Client) resolveRetryLocked(
	previousAttempt catalog.ScanAttemptID,
	loadErr error,
) error {
	if previousAttempt.IsZero() {
		return loadErr
	}
	var failure DirectoryFailure
	if errors.As(loadErr, &failure) && failure.AttemptID == previousAttempt {
		return ErrPageConflict
	}
	return loadErr
}

func (c *Client) cacheLoadResultLocked(
	directory catalog.DirectoryID,
	call *loadCall,
	snapshot catalog.DirectorySnapshot,
	bytesUsed uint64,
	loadErr error,
) error {
	if loadErr == nil {
		return c.cacheResultLocked(directory, call, snapshot, nil, time.Time{}, bytesUsed)
	}
	var failure DirectoryFailure
	if !errors.As(loadErr, &failure) {
		return loadErr
	}
	retryAt := time.Time{}
	if failure.Retryable {
		retryAt = c.now().Add(failure.RetryAfter)
	}
	if err := c.cacheResultLocked(
		directory, call, catalog.DirectorySnapshot{}, &failure, retryAt, DirectoryFailureMemoryBytes,
	); err != nil {
		return err
	}
	return failure
}

func (c *Client) cacheResultLocked(
	directory catalog.DirectoryID,
	call *loadCall,
	snapshot catalog.DirectorySnapshot,
	failure *DirectoryFailure,
	retryAt time.Time,
	bytesUsed uint64,
) error {
	previous := call.previousResult
	previousCurrent := previous != nil && c.cache[directory] == previous && previous.resident
	reclaimPrevious := previousCurrent && previous.leases == 0
	projectedEntries := c.residentEntries + 1
	projectedBytes := c.usedBytes + c.leaseClaimBytes
	if reclaimPrevious {
		projectedEntries--
		projectedBytes -= previous.bytes
	}
	if projectedEntries > c.maxDirectories || projectedBytes > c.maxCacheBytes ||
		bytesUsed > c.maxCacheBytes-projectedBytes {
		return ErrClientBudget
	}
	entry := &cachedResult{
		directory: directory, snapshot: snapshot, failure: failure, retryAt: retryAt,
		bytes: bytesUsed, persistent: call.persistentWaiters > 0, resident: true,
	}
	if previousCurrent && previous.persistent {
		entry.persistent = true
	}
	for claim := range call.acquireClaims {
		if claim.released {
			continue
		}
		claim.entry = entry
		entry.leases++
	}
	c.cache[directory] = entry
	c.usedBytes += bytesUsed
	c.residentEntries++
	if previousCurrent {
		previous.persistent = false
		c.maybeEvictResultLocked(previous)
	}
	return nil
}

func (c *Client) fetchGeneration(ctx context.Context, directory catalog.DirectoryID) (catalog.DirectorySnapshot, uint64, error) {
	assembler, err := NewAssembler(c.shareInstance, directory, c.maxPages)
	if err != nil {
		return catalog.DirectorySnapshot{}, 0, err
	}
	var bytesUsed uint64
	request, requestErr := assembler.NextRequest()
	if requestErr != nil {
		return catalog.DirectorySnapshot{}, bytesUsed, requestErr
	}
	verified, fetchErr := c.fetchVerifiedPageForLoad(ctx, request, &bytesUsed)
	if fetchErr != nil {
		return catalog.DirectorySnapshot{}, bytesUsed, fetchErr
	}
	status, acceptErr := assembler.Accept(verified)
	if acceptErr != nil {
		return catalog.DirectorySnapshot{}, bytesUsed, acceptErr
	}
	if status == GenerationCommitted {
		snapshot, ok := assembler.Snapshot()
		if !ok {
			return catalog.DirectorySnapshot{}, bytesUsed, errors.New("catalog assembler reported commit without a snapshot")
		}
		return snapshot, bytesUsed, nil
	}
	page0 := verified.Page
	if page0.PageCount() > c.maxPages {
		return catalog.DirectorySnapshot{}, bytesUsed, ErrClientBudget
	}
	// Page 0 is already accepted; <= 2 total pages leaves at most one remaining
	// page with no concurrent overlap, so avoid allocating a pagePipeline.
	if c.maxConcurrent <= 1 || page0.PageCount() <= 2 {
		return c.fetchRemainingSerial(ctx, assembler, bytesUsed)
	}
	return c.fetchRemainingPipelined(ctx, assembler, directory, page0, bytesUsed)
}

func (c *Client) fetchRemainingSerial(
	ctx context.Context,
	assembler *Assembler,
	bytesUsed uint64,
) (catalog.DirectorySnapshot, uint64, error) {
	for {
		request, requestErr := assembler.NextRequest()
		if requestErr != nil {
			return catalog.DirectorySnapshot{}, bytesUsed, requestErr
		}
		verified, fetchErr := c.fetchVerifiedPageForLoad(ctx, request, &bytesUsed)
		if fetchErr != nil {
			return catalog.DirectorySnapshot{}, bytesUsed, fetchErr
		}
		status, acceptErr := assembler.Accept(verified)
		if acceptErr != nil {
			return catalog.DirectorySnapshot{}, bytesUsed, acceptErr
		}
		if status == GenerationCommitted {
			snapshot, ok := assembler.Snapshot()
			if !ok {
				return catalog.DirectorySnapshot{}, bytesUsed, errors.New("catalog assembler reported commit without a snapshot")
			}
			return snapshot, bytesUsed, nil
		}
	}
}

func (c *Client) fetchRemainingPipelined(
	ctx context.Context,
	assembler *Assembler,
	directory catalog.DirectoryID,
	page0 catalog.CatalogPage,
	bytesUsed uint64,
) (catalog.DirectorySnapshot, uint64, error) {
	pipeline, err := c.startLoadPipeline(ctx, directory, page0.Generation(), page0.PageCount()-1)
	if err != nil {
		return catalog.DirectorySnapshot{}, bytesUsed, err
	}
	for expected := uint32(1); expected < page0.PageCount(); expected++ {
		verified, takeErr := pipeline.take(ctx)
		if takeErr != nil {
			return catalog.DirectorySnapshot{}, bytesUsed + pipeline.stopAndWait(), takeErr
		}
		status, acceptErr := assembler.Accept(verified)
		if acceptErr != nil {
			return catalog.DirectorySnapshot{}, bytesUsed + pipeline.stopAndWait(), acceptErr
		}
		if status == GenerationCommitted {
			bytesUsed += pipeline.stopAndWait()
			snapshot, ok := assembler.Snapshot()
			if !ok {
				return catalog.DirectorySnapshot{}, bytesUsed, errors.New("catalog assembler reported commit without a snapshot")
			}
			return snapshot, bytesUsed, nil
		}
		pipeline.pump(false)
	}
	return catalog.DirectorySnapshot{}, bytesUsed + pipeline.stopAndWait(), errors.New("catalog assembler finished without commit")
}

func (c *Client) fetchVerifiedPageForLoad(
	ctx context.Context,
	request ListRequest,
	bytesUsed *uint64,
) (VerifiedObject, error) {
	c.pageSlots.acquireDirect()
	defer c.pageSlots.release()

	verified, charged, err := c.fetchAndVerifyPage(ctx, c.transport, c.verifier, request, true)
	*bytesUsed += charged
	return verified, err
}

// fetchAndVerifyPage is the single security boundary for raw catalog page
// objects: wire length bounds and optional inflight budget reservation run
// before Verify so over-budget payloads never reach signature verification or
// decoding. On error, charged reports every byte already reserved against
// c.inflightBytes so callers can refund accurately.
func (c *Client) fetchAndVerifyPage(
	ctx context.Context,
	transport PageTransport,
	verifier ObjectVerifier,
	request ListRequest,
	accountInflight bool,
) (VerifiedObject, uint64, error) {
	objectBytes, fetchErr := transport.FetchPage(ctx, request)
	if fetchErr != nil {
		return VerifiedObject{}, 0, fetchErr
	}
	if len(objectBytes) == 0 || uint64(len(objectBytes)) > uint64(c.maxObjectBytes) {
		return VerifiedObject{}, 0, fmt.Errorf("%w: catalog object length %d", ErrClientBudget, len(objectBytes))
	}
	var charged uint64
	if accountInflight {
		objectCharge := uint64(len(objectBytes))
		if reserveErr := c.reserveInflight(objectCharge); reserveErr != nil {
			return VerifiedObject{}, charged, ErrClientBudget
		}
		charged += objectCharge
	}
	verified, verifyErr := verifier.Verify(ctx, c.shareInstance, request, objectBytes)
	if verifyErr != nil {
		return VerifiedObject{}, charged, fmt.Errorf("verify catalog object: %w", verifyErr)
	}
	if identityErr := validateVerifiedResponse(c.shareInstance, request, verified); identityErr != nil {
		return VerifiedObject{}, charged, identityErr
	}
	if accountInflight && verified.Failure == nil {
		pageCharge := verified.Page.EstimatedMemoryBytes()
		if reserveErr := c.reserveInflight(pageCharge); reserveErr != nil {
			return VerifiedObject{}, charged, ErrClientBudget
		}
		charged += pageCharge
	}
	return verified, charged, nil
}

func (c *Client) reserveInflight(bytes uint64) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if bytes > c.availableBytesLocked() {
		return ErrClientBudget
	}
	c.inflightBytes += bytes
	return nil
}

func validateVerifiedResponse(
	instance catalog.ShareInstance,
	request ListRequest,
	verified VerifiedObject,
) error {
	if verified.Failure != nil {
		if !verified.Page.ShareInstance().IsZero() {
			return ErrUnverifiedObject
		}
		failure := *verified.Failure
		if failure.ShareInstance != instance || failure.DirectoryID != request.directory ||
			request.pageIndex != 0 || request.generation != nil {
			return ErrResponseIdentity
		}
		return nil
	}
	page := verified.Page
	if page.ShareInstance().IsZero() {
		return ErrUnverifiedObject
	}
	if page.ShareInstance() != instance || page.DirectoryID() != request.directory || page.PageIndex() != request.pageIndex {
		return ErrResponseIdentity
	}
	if request.generation != nil && page.Generation() != *request.generation {
		return ErrResponseIdentity
	}
	return nil
}

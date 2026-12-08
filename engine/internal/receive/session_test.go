package receive

import (
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"math"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/windshare/windshare/connectivity/relayset"
	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/downloadmetrics"
	"github.com/windshare/windshare/core/link"
	receiversession "github.com/windshare/windshare/core/session/receiversession"
	transferlanes "github.com/windshare/windshare/core/transfer/lanes"
	"github.com/windshare/windshare/engine/internal/task"
)

func validSessionCapability(t *testing.T) link.Link {
	t.Helper()
	pub := ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize)).Public().(ed25519.PublicKey)
	secret := make([]byte, link.ReadSecretBytes)
	secret[0] = 0x19
	capLink, err := link.NewSenderAuthenticated(secret, pub, []string{"https://relay.example"})
	if err != nil {
		t.Fatalf("new capability: %v", err)
	}
	return capLink
}

func makeTestCatalogPage(t *testing.T, dir catalog.DirectoryID, pageIndex uint32, fileName string, terminal bool) catalog.CatalogPage {
	t.Helper()
	var inst catalog.ShareInstance
	inst[0] = 0x55
	var gen catalog.DirectoryGeneration
	gen[0] = 0x01
	var fid catalog.FileID
	fid[0] = byte(pageIndex + 1)
	entry, err := catalog.NewFileEntry(fid, fileName, 1024, catalog.ModifiedTime{})
	if err != nil {
		t.Fatalf("new file entry: %v", err)
	}
	pageCount := pageIndex + 1
	if !terminal {
		pageCount = pageIndex + 2
	}
	page, _, err := catalog.NewCatalogPage(catalog.CatalogPageSpec{
		ShareInstance: inst,
		DirectoryID:   dir,
		Generation:    gen,
		PageIndex:     pageIndex,
		PageCount:     pageCount,
		Entries:       []catalog.Entry{entry},
	})
	if err != nil {
		t.Fatalf("new catalog page: %v", err)
	}
	return page
}

func TestSessionValidationStateAndOutcomeClassification(t *testing.T) {
	if _, err := NewSession(SessionRequest{}, Dependencies{}); err == nil {
		t.Fatalf("expected invalid request error for empty capability")
	}
	capLink := validSessionCapability(t)
	if _, err := NewSession(SessionRequest{Capability: capLink, WaitTimeout: -time.Second}, Dependencies{}); err == nil {
		t.Fatalf("expected invalid request error for negative timeout")
	}

	s, err := NewSession(SessionRequest{
		Capability:   capLink,
		Connectivity: ConnectivityAuto,
	}, Dependencies{})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer s.cancel()

	var notifications int
	s.mu.Lock()
	s.notify = func() { notifications++ }
	s.mu.Unlock()

	if snap := s.Snapshot(); snap.State != SessionConnecting {
		t.Fatalf("initial state = %v, want connecting", snap.State)
	}
	s.setState(SessionConnected)
	s.setState(SessionConnected) // duplicate ignored
	s.setContentPath(ContentPathDirect)
	s.setContentPath(ContentPathDirect) // duplicate ignored
	if notifications != 2 {
		t.Fatalf("expected 2 notifications, got %d", notifications)
	}
	if snap := s.Snapshot(); snap.State != SessionConnected || snap.ContentPath != ContentPathDirect {
		t.Fatalf("unexpected snapshot: %+v", snap)
	}

	// Scan progress ignores directories outside an active browse (e.g. background
	// TransferJob subdirectory walks) and clears when the browse ends.
	var dirA, bgDir catalog.DirectoryID
	dirA[0] = 0x0A
	bgDir[0] = 0x0B
	_ = s.observeCatalogScanProgress(context.Background(), receiversession.CatalogScanProgress{
		DirectoryID:       bgDir,
		DiscoveredEntries: 1,
	})
	if snap := s.Snapshot(); snap.ScanProgress != nil {
		t.Fatalf("expected non-browsed scan progress to be ignored, got %+v", snap.ScanProgress)
	}
	finishBrowse := s.beginBrowseScan(dirA)
	_ = s.observeCatalogScanProgress(context.Background(), receiversession.CatalogScanProgress{
		DirectoryID:       bgDir,
		DiscoveredEntries: 1,
	})
	if snap := s.Snapshot(); snap.ScanProgress != nil {
		t.Fatalf("expected unrelated directory scan progress during browse to be ignored, got %+v", snap.ScanProgress)
	}
	_ = s.observeCatalogScanProgress(context.Background(), receiversession.CatalogScanProgress{
		DirectoryID:       dirA,
		DiscoveredEntries: 50,
	})
	if snap := s.Snapshot(); snap.ScanProgress == nil || snap.ScanProgress.DiscoveredEntries != 50 {
		t.Fatalf("expected scan progress 50, got %+v", snap.ScanProgress)
	}
	finishBrowse()
	if snap := s.Snapshot(); snap.ScanProgress != nil {
		t.Fatalf("expected cleared scan progress, got %+v", snap.ScanProgress)
	}

	// Outcome classification branches.
	if out, cls := s.classifySessionOutcome(nil, nil, false, errors.New("cleanup")); out != task.OutcomeFailed || cls != task.FailureLocal {
		t.Fatalf("cleanup failure classification = (%v, %v)", out, cls)
	}
	if out, cls := s.classifySessionOutcome(nil, errors.New("boom"), false, errors.New("cleanup")); out != task.OutcomeFailed || cls != task.FailureNetwork {
		t.Fatalf("primary+cleanup failure classification = (%v, %v)", out, cls)
	}
	if out, cls := s.classifySessionOutcome(nil, relayset.ErrReceiverShareStopped, true, errors.New("cleanup")); out != task.OutcomeFailed || cls != task.FailureNetwork {
		t.Fatalf("stopped+cleanup failure classification = (%v, %v)", out, cls)
	}
	if out, cls := s.classifySessionOutcome(context.Canceled, nil, false, nil); out != task.OutcomeCancelled || cls != task.FailureNone {
		t.Fatalf("canceled classification = (%v, %v)", out, cls)
	}
	if out, cls := s.classifySessionOutcome(nil, nil, true, nil); out != task.OutcomeFailed || cls != task.FailureNetwork {
		t.Fatalf("stopped classification = (%v, %v)", out, cls)
	}
	if out, cls := s.classifySessionOutcome(context.Canceled, relayset.ErrReceiverShareStopped, true, nil); out != task.OutcomeFailed || cls != task.FailureNetwork {
		t.Fatalf("stopped-with-late-cancel classification = (%v, %v)", out, cls)
	}
	if out, cls := s.classifySessionOutcome(nil, errors.New("boom"), false, nil); out != task.OutcomeFailed || cls != task.FailureNetwork {
		t.Fatalf("error classification = (%v, %v)", out, cls)
	}
	if out, cls := s.classifySessionOutcome(nil, nil, false, nil); out != task.OutcomeStopped || cls != task.FailureNone {
		t.Fatalf("clean stop classification = (%v, %v)", out, cls)
	}

	cleanupOnlyErr := errors.New("native close failed")
	cleanupComp := s.sessionCompletion(context.Canceled, task.OutcomeFailed, task.FailureLocal, nil, cleanupOnlyErr, downloadmetrics.Snapshot{Final: true})
	if cleanupComp.Outcome != task.OutcomeFailed || cleanupComp.FailureClass != task.FailureLocal ||
		cleanupComp.Err != nil || !errors.Is(cleanupComp.CleanupError, cleanupOnlyErr) ||
		cleanupComp.CleanupClass != task.FailureLocal || !cleanupComp.Settlement.Valid() {
		t.Fatalf("cleanup-only sessionCompletion = %+v", cleanupComp)
	}
	primaryErr := errors.New("transport failed")
	dualComp := s.sessionCompletion(nil, task.OutcomeFailed, task.FailureNetwork, primaryErr, cleanupOnlyErr, downloadmetrics.Snapshot{Final: true})
	if dualComp.Outcome != task.OutcomeFailed || dualComp.FailureClass != task.FailureNetwork ||
		!errors.Is(dualComp.Err, primaryErr) || errors.Is(dualComp.Err, cleanupOnlyErr) ||
		!errors.Is(dualComp.CleanupError, cleanupOnlyErr) || dualComp.CleanupClass != task.FailureLocal || !dualComp.Settlement.Valid() {
		t.Fatalf("dual-failure sessionCompletion = %+v", dualComp)
	}

	s.finishState(nil, relayset.ErrReceiverShareStopped, true)
	if err := s.unavailableError(); !errors.Is(err, relayset.ErrReceiverShareStopped) {
		t.Fatalf("expected share stopped error, got %v", err)
	}
	comp := s.sessionCompletion(nil, task.OutcomeFailed, task.FailureNetwork, nil, nil, downloadmetrics.Snapshot{Final: true})
	if !comp.Value.ShareStopped || !errors.Is(comp.Err, ErrSessionUnavailable) {
		t.Fatalf("unexpected sessionCompletion: %+v", comp)
	}
	if snap := s.MetricsSnapshot(true); !snap.Final {
		t.Fatalf("expected final metrics snapshot")
	}
}

func TestSessionBrowseCacheLRUAndActivePathDetection(t *testing.T) {
	capLink := validSessionCapability(t)
	s, err := NewSession(SessionRequest{
		Capability:   capLink,
		Connectivity: ConnectivityRelayOnly,
	}, Dependencies{})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer s.cancel()

	// Fill past maxBrowseCacheDirs to exercise LRU eviction.
	for i := range maxBrowseCacheDirs + 3 {
		var dir catalog.DirectoryID
		dir[0] = byte(i + 1)
		page := makeTestCatalogPage(t, dir, 0, "file.bin", true)
		tok, _, _ := s.browse.BeginFetch(dir, 0, false)
		if _, err := s.browse.CommitFetch(context.Background(), &tok, []catalog.CatalogPage{page}, page, nil, 1, nil, maxBrowseCacheBytes); err != nil {
			t.Fatalf("CommitFetch dir %d: %v", i, err)
		}
	}
	if cachedDirs := s.browse.DirCount(); cachedDirs > maxBrowseCacheDirs {
		t.Fatalf("browse cache exceeded limit: %d > %d", cachedDirs, maxBrowseCacheDirs)
	}

	var newestDir catalog.DirectoryID
	newestDir[0] = byte(maxBrowseCacheDirs + 3)
	cached, ok := s.browse.Get(newestDir, 0)
	if !ok || cached.PageCount() != 1 || !cached.Terminal() || len(cached.Entries()) != 1 {
		t.Fatalf("expected cached hit for newest dir, got ok=%v page=%+v", ok, cached)
	}
	if _, miss := s.browse.Get(newestDir, 5); miss {
		t.Fatalf("expected cache miss for out-of-range page")
	}

	// Verify activePathFromActivity across Direct, Relay, Direct+Relay, and stale entries.
	now := time.Now()
	if p := activePathFromActivity(nil, now); p != 0 {
		t.Fatalf("expected 0 path for empty activity, got %v", p)
	}
	stale := []transferlanes.ContentActivity{{
		Route:         transferlanes.RouteDirect,
		AdmittedLanes: 1,
		UsefulBytes:   1024,
		LastUsefulAt:  now.Add(-time.Minute),
	}}
	if p := activePathFromActivity(stale, now); p != 0 {
		t.Fatalf("expected 0 path for stale activity, got %v", p)
	}
	directOnly := []transferlanes.ContentActivity{{
		Route:         transferlanes.RouteDirect,
		AdmittedLanes: 1,
		UsefulBytes:   1024,
		LastUsefulAt:  now,
	}}
	if p := activePathFromActivity(directOnly, now); p != ContentPathDirect {
		t.Fatalf("expected direct path, got %v", p)
	}
	both := append(directOnly, transferlanes.ContentActivity{
		Route:         transferlanes.RouteRelay,
		AdmittedLanes: 1,
		UsefulBytes:   512,
		LastUsefulAt:  now,
	})
	if p := activePathFromActivity(both, now); p != ContentPathDirectAndRelay {
		t.Fatalf("expected direct+relay path, got %v", p)
	}
}

func makeMultiPageCatalogFixture(t *testing.T, dir catalog.DirectoryID, count uint32) []catalog.CatalogPage {
	t.Helper()
	var gen catalog.DirectoryGeneration
	gen[0] = 0x09
	return makeMultiPageCatalogFixtureWithGeneration(t, dir, gen, count)
}

func makeMultiPageCatalogFixtureWithGeneration(
	t *testing.T,
	dir catalog.DirectoryID,
	gen catalog.DirectoryGeneration,
	count uint32,
) []catalog.CatalogPage {
	t.Helper()
	var inst catalog.ShareInstance
	inst[0] = 0x55
	pages := make([]catalog.CatalogPage, 0, count)
	var prev catalog.PageCommitment
	for idx := range count {
		var fid catalog.FileID
		fid[0] = byte(idx + 1)
		fid[1] = dir[0]
		fid[2] = gen[0]
		entry, err := catalog.NewFileEntry(fid, fmt.Sprintf("item-%03d.bin", idx), 1024, catalog.ModifiedTime{})
		if err != nil {
			t.Fatalf("new file entry %d: %v", idx, err)
		}
		page, _, err := catalog.NewCatalogPage(catalog.CatalogPageSpec{
			ShareInstance: inst,
			DirectoryID:   dir,
			Generation:    gen,
			PageIndex:     idx,
			PageCount:     count,
			Previous:      prev,
			Entries:       []catalog.Entry{entry},
		})
		if err != nil {
			t.Fatalf("new catalog page %d: %v", idx, err)
		}
		prev = page.Commitment()
		pages = append(pages, page)
	}
	return pages
}

type fakeBrowseCursor struct {
	pages    []catalog.CatalogPage
	idx      int
	nextHook func(context.Context, int) error
	inflight atomic.Bool
	closed   atomic.Bool
	onNext   func()
	onClose  func()
}

func (c *fakeBrowseCursor) Next(ctx context.Context) (catalog.CatalogPage, bool, error) {
	if !c.inflight.CompareAndSwap(false, true) {
		return catalog.CatalogPage{}, false, errors.New("concurrent Next on shared cursor")
	}
	defer c.inflight.Store(false)
	if c.closed.Load() {
		return catalog.CatalogPage{}, false, errors.New("cursor closed")
	}
	if c.onNext != nil {
		c.onNext()
	}
	if c.nextHook != nil {
		if err := c.nextHook(ctx, c.idx); err != nil {
			return catalog.CatalogPage{}, false, err
		}
	}
	if c.idx >= len(c.pages) {
		return catalog.CatalogPage{}, false, nil
	}
	page := c.pages[c.idx]
	c.idx++
	return page, true, nil
}

func (c *fakeBrowseCursor) Close() error {
	if c.closed.CompareAndSwap(false, true) && c.onClose != nil {
		c.onClose()
	}
	return nil
}

type fakeBrowseOpener struct {
	pagesByDir map[catalog.DirectoryID][]catalog.CatalogPage
	nextHook   func(context.Context, catalog.DirectoryID, int) error
	opens      atomic.Int32
	nextCalls  atomic.Int32
	closeCalls atomic.Int32
}

func (o *fakeBrowseOpener) OpenDirectoryPagesLive(_ context.Context, dir catalog.DirectoryID) (catalog.DirectoryPageCursor, error) {
	o.opens.Add(1)
	pages, ok := o.pagesByDir[dir]
	if !ok {
		return nil, errors.New("unknown directory")
	}
	var hook func(context.Context, int) error
	if o.nextHook != nil {
		hook = func(ctx context.Context, idx int) error {
			return o.nextHook(ctx, dir, idx)
		}
	}
	return &fakeBrowseCursor{
		pages:    pages,
		nextHook: hook,
		onNext:   func() { o.nextCalls.Add(1) },
		onClose:  func() { o.closeCalls.Add(1) },
	}, nil
}

type fakeBrowsePrefetchSink struct {
	mu            sync.Mutex
	dirs          map[catalog.DirectoryID][]catalog.CatalogPage
	records       [][]catalog.CatalogPage
	invalidations int
}

func newFakeBrowsePrefetchSink() *fakeBrowsePrefetchSink {
	return &fakeBrowsePrefetchSink{
		dirs: make(map[catalog.DirectoryID][]catalog.CatalogPage),
	}
}

func (f *fakeBrowsePrefetchSink) RecordPrefetchedDirectory(dir catalog.DirectoryID, pages []catalog.CatalogPage) {
	f.mu.Lock()
	defer f.mu.Unlock()
	copied := append([]catalog.CatalogPage(nil), pages...)
	f.dirs[dir] = copied
	f.records = append(f.records, copied)
}

func (f *fakeBrowsePrefetchSink) InvalidatePrefetchedDirectoryGeneration(dir catalog.DirectoryID, generation catalog.DirectoryGeneration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	pages, ok := f.dirs[dir]
	if !ok || (len(pages) > 0 && pages[0].Generation() == generation) {
		return
	}
	delete(f.dirs, dir)
	f.invalidations++
}

func TestSessionIncrementalCursorBrowseCacheAndPrefetch(t *testing.T) {
	ctx := context.Background()
	capLink := validSessionCapability(t)

	t.Run("sequential forward paging reuses cursor in O(1) and records complete prefetch", func(t *testing.T) {
		s, err := NewSession(SessionRequest{Capability: capLink, Connectivity: ConnectivityRelayOnly}, Dependencies{})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = s.teardown() }()

		var dir catalog.DirectoryID
		dir[0] = 0x11
		pages := makeMultiPageCatalogFixture(t, dir, 5)
		opener := &fakeBrowseOpener{pagesByDir: map[catalog.DirectoryID][]catalog.CatalogPage{dir: pages}}
		prefetch := newFakeBrowsePrefetchSink()

		// Step forward 0 -> 1 -> 2, step back to 1 -> 2 (cache hits), then continue 3 -> 4.
		for _, want := range []uint32{0, 1, 2} {
			got, err := s.listDirectoryPage(ctx, opener, prefetch, dir, want, false)
			if err != nil || got.PageIndex != want || got.PageCount != 5 {
				t.Fatalf("page %d = (%+v, %v)", want, got, err)
			}
		}
		if opener.opens.Load() != 1 || opener.nextCalls.Load() != 3 {
			t.Fatalf("after pages 0..2: opens=%d nexts=%d, want 1 and 3", opener.opens.Load(), opener.nextCalls.Load())
		}
		for _, cachedIdx := range []uint32{1, 2, 0} {
			got, err := s.listDirectoryPage(ctx, opener, prefetch, dir, cachedIdx, false)
			if err != nil || got.PageIndex != cachedIdx {
				t.Fatalf("cached page %d = (%+v, %v)", cachedIdx, got, err)
			}
		}
		if opener.nextCalls.Load() != 3 {
			t.Fatalf("backward cache hits triggered extra fetches: nexts=%d", opener.nextCalls.Load())
		}
		for _, want := range []uint32{3, 4} {
			got, err := s.listDirectoryPage(ctx, opener, prefetch, dir, want, false)
			if err != nil || got.PageIndex != want || got.HasMore() != (want < 4) {
				t.Fatalf("page %d = (%+v, %v)", want, got, err)
			}
		}
		if opener.opens.Load() != 1 || opener.nextCalls.Load() != 5 || opener.closeCalls.Load() != 1 {
			t.Fatalf("final counts opens=%d nexts=%d closes=%d, want 1/5/1", opener.opens.Load(), opener.nextCalls.Load(), opener.closeCalls.Load())
		}
		if len(prefetch.records) != 1 || len(prefetch.records[0]) != 5 {
			t.Fatalf("expected 1 complete 5-page prefetch record, got %d records", len(prefetch.records))
		}
	})

	t.Run("wide directory exceeding cache cap keeps sliding page window and O(1) forward cursor", func(t *testing.T) {
		s, err := NewSession(SessionRequest{Capability: capLink, Connectivity: ConnectivityRelayOnly}, Dependencies{})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = s.teardown() }()

		var dir catalog.DirectoryID
		dir[0] = 0x22
		pages := makeMultiPageCatalogFixture(t, dir, 5)
		// Fit only 2 pages at a time in browse cache.
		s.browse.SetMaxBytes(pages[0].EstimatedMemoryBytes() * 2)
		opener := &fakeBrowseOpener{pagesByDir: map[catalog.DirectoryID][]catalog.CatalogPage{dir: pages}}
		prefetch := newFakeBrowsePrefetchSink()

		for want := range uint32(4) {
			if _, err := s.listDirectoryPage(ctx, opener, prefetch, dir, want, false); err != nil {
				t.Fatalf("page %d failed: %v", want, err)
			}
		}
		if opener.opens.Load() != 1 || opener.nextCalls.Load() != 4 {
			t.Fatalf("wide forward paging opens=%d nexts=%d, want 1 and 4", opener.opens.Load(), opener.nextCalls.Load())
		}
		// Previous page (page 2) stays hot in the 2-page sliding window (0 RPC).
		if got, err := s.listDirectoryPage(ctx, opener, prefetch, dir, 2, false); err != nil || got.PageIndex != 2 {
			t.Fatalf("sliding window previous page 2 = (%+v, %v)", got, err)
		}
		if opener.nextCalls.Load() != 4 {
			t.Fatalf("sliding window hit caused extra fetch: nexts=%d", opener.nextCalls.Load())
		}
		// Continue to terminal page 4: still reuses the frontier cursor, and does NOT
		// publish an incomplete slice to RecordPrefetchedDirectory.
		if got, err := s.listDirectoryPage(ctx, opener, prefetch, dir, 4, false); err != nil || got.PageIndex != 4 {
			t.Fatalf("terminal page 4 = (%+v, %v)", got, err)
		}
		if opener.opens.Load() != 1 || opener.nextCalls.Load() != 5 || opener.closeCalls.Load() != 1 {
			t.Fatalf("wide terminal opens=%d nexts=%d closes=%d, want 1/5/1", opener.opens.Load(), opener.nextCalls.Load(), opener.closeCalls.Load())
		}
		if len(prefetch.records) != 0 {
			t.Fatalf("evicted wide directory must not record incomplete prefetch, got %d calls", len(prefetch.records))
		}
	})

	t.Run("error discards cursor without losing cached prefix and forceRefresh resets cursor", func(t *testing.T) {
		s, err := NewSession(SessionRequest{Capability: capLink, Connectivity: ConnectivityRelayOnly}, Dependencies{})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = s.teardown() }()

		var dir catalog.DirectoryID
		dir[0] = 0x33
		pages := makeMultiPageCatalogFixture(t, dir, 4)
		var failPage1 atomic.Bool
		failPage1.Store(true)
		opener := &fakeBrowseOpener{
			pagesByDir: map[catalog.DirectoryID][]catalog.CatalogPage{dir: pages},
			nextHook: func(_ context.Context, _ catalog.DirectoryID, idx int) error {
				if idx == 1 && failPage1.Load() {
					return errors.New("transient page 1 failure")
				}
				return nil
			},
		}

		if _, err := s.listDirectoryPage(ctx, opener, nil, dir, 0, false); err != nil {
			t.Fatalf("page 0: %v", err)
		}
		if _, err := s.listDirectoryPage(ctx, opener, nil, dir, 1, false); err == nil {
			t.Fatal("expected transient failure on page 1")
		}
		if opener.closeCalls.Load() != 1 {
			t.Fatalf("errored cursor was not closed: closes=%d", opener.closeCalls.Load())
		}
		// Cached page 0 remains intact after page 1 error.
		beforeNexts := opener.nextCalls.Load()
		if got, err := s.listDirectoryPage(ctx, opener, nil, dir, 0, false); err != nil || got.PageIndex != 0 {
			t.Fatalf("cached page 0 after error = (%+v, %v)", got, err)
		}
		if opener.nextCalls.Load() != beforeNexts {
			t.Fatalf("page 0 should still hit cache after page 1 error")
		}

		// Recovery opens a fresh cursor and advances cleanly.
		failPage1.Store(false)
		if got, err := s.listDirectoryPage(ctx, opener, nil, dir, 1, false); err != nil || got.PageIndex != 1 {
			t.Fatalf("retry page 1 = (%+v, %v)", got, err)
		}
		// Explicit forceRefresh closes retained cursor and restarts from page 0.
		if got, err := s.listDirectoryPage(ctx, opener, nil, dir, 0, true); err != nil || got.PageIndex != 0 {
			t.Fatalf("forceRefresh page 0 = (%+v, %v)", got, err)
		}
		if _, cached := s.browse.Get(dir, 1); cached {
			t.Fatalf("forceRefresh to page 0 should replace stale cached pages beyond page 0")
		}
		// Next forward step reuses the refreshed cursor (1 fetch).
		nextsBefore := opener.nextCalls.Load()
		if got, err := s.listDirectoryPage(ctx, opener, nil, dir, 1, false); err != nil || got.PageIndex != 1 {
			t.Fatalf("post-refresh page 1 = (%+v, %v)", got, err)
		}
		if opener.nextCalls.Load()-nextsBefore != 1 {
			t.Fatalf("expected 1 incremental fetch after forceRefresh, got %d", opener.nextCalls.Load()-nextsBefore)
		}
	})

	t.Run("concurrent browse calls, LRU cursor eviction, out-of-range pageIndex, and teardown close all cursors", func(t *testing.T) {
		s, err := NewSession(SessionRequest{Capability: capLink, Connectivity: ConnectivityRelayOnly}, Dependencies{})
		if err != nil {
			t.Fatal(err)
		}

		var dir catalog.DirectoryID
		dir[0] = 0x44
		pages := makeMultiPageCatalogFixture(t, dir, 4)
		enteredPage1 := make(chan struct{})
		releasePage1 := make(chan struct{})
		var gateOnce sync.Once
		opener := &fakeBrowseOpener{
			pagesByDir: map[catalog.DirectoryID][]catalog.CatalogPage{dir: pages},
			nextHook: func(ctx context.Context, d catalog.DirectoryID, idx int) error {
				if d == dir && idx == 1 {
					first := false
					gateOnce.Do(func() {
						first = true
						close(enteredPage1)
					})
					if first {
						select {
						case <-releasePage1:
						case <-ctx.Done():
							return ctx.Err()
						}
					}
				}
				return nil
			},
		}

		// Populate cursor at nextIndex = 1.
		if _, err := s.listDirectoryPage(ctx, opener, nil, dir, 0, false); err != nil {
			t.Fatal(err)
		}
		errCh := make(chan error, 1)
		go func() {
			_, callErr := s.listDirectoryPage(ctx, opener, nil, dir, 1, false)
			errCh <- callErr
		}()
		<-enteredPage1

		// Concurrent call for page 2 must NOT share the checked-out cursor (would fail fakeBrowseCursor.inflight).
		if got, err := s.listDirectoryPage(ctx, opener, nil, dir, 2, false); err != nil || got.PageIndex != 2 {
			t.Fatalf("concurrent page 2 = (%+v, %v)", got, err)
		}
		close(releasePage1)
		if callErr := <-errCh; callErr != nil {
			t.Fatalf("first concurrent page 1 failed: %v", callErr)
		}

		// Huge out-of-range pageIndex must fail cleanly without overflow or leaking cursor.
		if _, err := s.listDirectoryPage(ctx, opener, nil, dir, math.MaxUint32, false); !errors.Is(err, catalog.ErrPageSequence) {
			t.Fatalf("out-of-range pageIndex err = %v, want ErrPageSequence", err)
		}

		// Open more than maxBrowseCursors distinct multi-page directories to trigger cursor LRU eviction.
		for i := range maxBrowseCursors + 2 {
			var other catalog.DirectoryID
			other[0] = byte(0x60 + i)
			opener.pagesByDir[other] = makeMultiPageCatalogFixture(t, other, 3)
			if _, err := s.listDirectoryPage(ctx, opener, nil, other, 0, false); err != nil {
				t.Fatalf("dir %d page 0: %v", i, err)
			}
		}
		if retained := s.browse.CursorCount(); retained > maxBrowseCursors {
			t.Fatalf("retained cursors = %d > maxBrowseCursors %d", retained, maxBrowseCursors)
		}

		// Teardown must close every remaining retained cursor.
		_ = s.teardown()
		if opener.opens.Load() != opener.closeCalls.Load() {
			t.Fatalf("leaked cursors: opens=%d closes=%d", opener.opens.Load(), opener.closeCalls.Load())
		}
	})

	t.Run("forceRefresh preserves same-generation prefetch and invalidates stale generation", func(t *testing.T) {
		s, err := NewSession(SessionRequest{Capability: capLink, Connectivity: ConnectivityRelayOnly}, Dependencies{})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = s.teardown() }()

		var dir catalog.DirectoryID
		dir[0] = 0x77
		var gen1, gen2 catalog.DirectoryGeneration
		gen1[0] = 0x11
		gen2[0] = 0x22
		pages1 := makeMultiPageCatalogFixtureWithGeneration(t, dir, gen1, 3)
		pages2 := makeMultiPageCatalogFixtureWithGeneration(t, dir, gen2, 3)

		var failFetch atomic.Bool
		opener := &fakeBrowseOpener{
			pagesByDir: map[catalog.DirectoryID][]catalog.CatalogPage{dir: pages1},
			nextHook: func(_ context.Context, _ catalog.DirectoryID, _ int) error {
				if failFetch.Load() {
					return errors.New("transient refresh failure")
				}
				return nil
			},
		}
		prefetch := newFakeBrowsePrefetchSink()

		// Browse complete 3-page gen1 directory to populate prefetch.
		for want := range uint32(3) {
			if _, err := s.listDirectoryPage(ctx, opener, prefetch, dir, want, false); err != nil {
				t.Fatalf("initial page %d: %v", want, err)
			}
		}
		if len(prefetch.dirs[dir]) != 3 || prefetch.dirs[dir][0].Generation() != gen1 {
			t.Fatalf("expected gen1 prefetch recorded, got %+v", prefetch.dirs[dir])
		}

		// Failed forceRefresh on an intermediate page must not disturb prefetch.
		failFetch.Store(true)
		if _, err := s.listDirectoryPage(ctx, opener, prefetch, dir, 1, true); err == nil {
			t.Fatal("expected failed forceRefresh")
		}
		if len(prefetch.dirs[dir]) != 3 || prefetch.invalidations != 0 {
			t.Fatalf("failed refresh disturbed prefetch: len=%d invalidations=%d", len(prefetch.dirs[dir]), prefetch.invalidations)
		}

		// Successful intermediate forceRefresh with the same generation preserves prefetch.
		failFetch.Store(false)
		if got, err := s.listDirectoryPage(ctx, opener, prefetch, dir, 1, true); err != nil || got.Generation != gen1 {
			t.Fatalf("same-gen refresh page 1 = (%+v, %v)", got, err)
		}
		if len(prefetch.dirs[dir]) != 3 || prefetch.invalidations != 0 {
			t.Fatalf("same-gen intermediate refresh dropped prefetch: len=%d invalidations=%d", len(prefetch.dirs[dir]), prefetch.invalidations)
		}

		// Intermediate forceRefresh observing a newer generation invalidates stale gen1 prefetch.
		opener.pagesByDir[dir] = pages2
		if got, err := s.listDirectoryPage(ctx, opener, prefetch, dir, 1, true); err != nil || got.Generation != gen2 {
			t.Fatalf("new-gen refresh page 1 = (%+v, %v)", got, err)
		}
		if _, exists := prefetch.dirs[dir]; exists || prefetch.invalidations != 1 {
			t.Fatalf("new-gen intermediate refresh failed to invalidate stale prefetch: exists=%v invalidations=%d", exists, prefetch.invalidations)
		}

		// Terminal page that does not fit in browse cache still invalidates an older generation in prefetch.
		prefetch.RecordPrefetchedDirectory(dir, pages1)
		s.browse.SetMaxBytes(pages2[0].EstimatedMemoryBytes() * 2)
		if got, err := s.listDirectoryPage(ctx, opener, prefetch, dir, 2, false); err != nil || got.Generation != gen2 {
			t.Fatalf("new-gen terminal page 2 = (%+v, %v)", got, err)
		}
		if _, exists := prefetch.dirs[dir]; exists || prefetch.invalidations != 2 {
			t.Fatalf("evicted new-gen terminal page failed to invalidate stale prefetch: exists=%v invalidations=%d", exists, prefetch.invalidations)
		}
	})
}

func TestDirectoryPageHasMore(t *testing.T) {
	tests := []struct {
		name  string
		index uint32
		count uint32
		want  bool
	}{
		{name: "zero page count", index: 0, count: 0, want: false},
		{name: "single page", index: 0, count: 1, want: false},
		{name: "first of multi-page", index: 0, count: 3, want: true},
		{name: "middle of multi-page", index: 1, count: 3, want: true},
		{name: "last of multi-page", index: 2, count: 3, want: false},
		{name: "index beyond page count", index: 3, count: 3, want: false},
		{name: "max index with single page does not wrap", index: math.MaxUint32, count: 1, want: false},
		{name: "max index with multi-page does not wrap", index: math.MaxUint32, count: 2, want: false},
		{name: "max index equals max count", index: math.MaxUint32, count: math.MaxUint32, want: false},
		{name: "penultimate of max count", index: math.MaxUint32 - 2, count: math.MaxUint32, want: true},
		{name: "last of max count", index: math.MaxUint32 - 1, count: math.MaxUint32, want: false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			page := DirectoryPage{PageIndex: tc.index, PageCount: tc.count}
			if got := page.HasMore(); got != tc.want {
				t.Fatalf("DirectoryPage{PageIndex: %d, PageCount: %d}.HasMore() = %v, want %v", tc.index, tc.count, got, tc.want)
			}
		})
	}
}

func TestSessionReplaceGuardsClosingAndNilActiveSession(t *testing.T) {
	capLink := validSessionCapability(t)

	t.Run("nil activeSession returns ErrSessionClosed without panic", func(t *testing.T) {
		s, err := NewSession(SessionRequest{Capability: capLink, Connectivity: ConnectivityRelayOnly}, Dependencies{})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = s.teardown() }()

		if _, err := s.replace(context.Background(), nil); !errors.Is(err, ErrSessionClosed) {
			t.Fatalf("replace with nil activeSession err = %v, want ErrSessionClosed", err)
		}
	})

	t.Run("closing session rejects replace without flipping attached tracker phase", func(t *testing.T) {
		s, err := NewSession(SessionRequest{Capability: capLink, Connectivity: ConnectivityRelayOnly}, Dependencies{})
		if err != nil {
			t.Fatal(err)
		}
		tracker := NewTracker("")
		tracker.SetPhase(PhaseRunning)
		lease := &ContentLease{session: s}

		s.mu.Lock()
		s.activeSession = &getReceiverSession{}
		s.attachedTrackers[lease] = tracker
		s.closing = true
		s.mu.Unlock()

		s.setAttachedPhase(PhaseReconnecting)
		if got := tracker.Snapshot().Phase; got != PhaseRunning {
			t.Fatalf("setAttachedPhase mutated tracker while closing: got %v, want PhaseRunning", got)
		}

		if _, err := s.replace(context.Background(), nil); !errors.Is(err, ErrSessionClosed) {
			t.Fatalf("replace while closing err = %v, want ErrSessionClosed", err)
		}
		if got := tracker.Snapshot().Phase; got != PhaseRunning {
			t.Fatalf("attached tracker phase changed during closing replace: got %v, want PhaseRunning", got)
		}

		canceled, cancel := context.WithCancel(context.Background())
		cancel()
		if _, err := s.replace(canceled, nil); !errors.Is(err, context.Canceled) {
			t.Fatalf("replace while closing with canceled ctx err = %v, want context.Canceled", err)
		}
	})

	t.Run("replace after teardown returns cleanly without panic", func(t *testing.T) {
		s, err := NewSession(SessionRequest{Capability: capLink, Connectivity: ConnectivityRelayOnly}, Dependencies{})
		if err != nil {
			t.Fatal(err)
		}
		if err := s.teardown(); err != nil {
			t.Fatalf("teardown: %v", err)
		}
		if _, err := s.replace(context.Background(), nil); !errors.Is(err, ErrSessionClosed) {
			t.Fatalf("replace after teardown err = %v, want ErrSessionClosed", err)
		}
	})
}

func TestSessionTeardownLatchesTerminalErrorBeforeWakingBeginOperation(t *testing.T) {
	capLink := validSessionCapability(t)

	t.Run("share stopped is latched before waking ready/lifetime waiters and while attached.Wait blocks", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			s, err := NewSession(SessionRequest{Capability: capLink, Connectivity: ConnectivityRelayOnly}, Dependencies{})
			if err != nil {
				t.Fatal(err)
			}

			var notifyCount atomic.Int32
			s.mu.Lock()
			s.notify = func() { notifyCount.Add(1) }
			s.mu.Unlock()

			// Pin teardown inside s.attached.Wait() so we can inspect concurrent
			// callers waking during the teardown window.
			s.attached.Add(1)

			const waiters = 4
			waiterErrs := make(chan error, waiters)
			for range waiters {
				go func() {
					_, _, callErr := s.beginOperation(context.Background())
					waiterErrs <- callErr
				}()
			}
			synctest.Wait()

			teardownDone := make(chan error, 1)
			go func() {
				teardownDone <- s.teardownWithState(nil, relayset.ErrReceiverShareStopped, true)
			}()
			synctest.Wait()

			select {
			case err := <-teardownDone:
				t.Fatalf("teardown finished while attached op still held: %v", err)
			default:
			}
			if notifyCount.Load() != 1 {
				t.Fatalf("notify count while draining teardown = %d, want 1", notifyCount.Load())
			}
			if snap := s.Snapshot(); snap.State != SessionStopped || !snap.ShareStopped || !errors.Is(snap.Err, relayset.ErrReceiverShareStopped) {
				t.Fatalf("snapshot during teardown = %+v, want SessionStopped/ShareStopped", snap)
			}

			// Waiters that were blocked on s.ready/s.lifetime must all receive ShareStopped, never ErrSessionClosed.
			for i := range waiters {
				if got := <-waiterErrs; !errors.Is(got, relayset.ErrReceiverShareStopped) || errors.Is(got, ErrSessionClosed) {
					t.Fatalf("waiter %d err = %v, want ErrReceiverShareStopped", i, got)
				}
			}

			// New callers entering beginOperation while teardown is still draining must also see ShareStopped.
			if _, _, got := s.beginOperation(context.Background()); !errors.Is(got, relayset.ErrReceiverShareStopped) || errors.Is(got, ErrSessionClosed) {
				t.Fatalf("mid-teardown beginOperation err = %v, want ErrReceiverShareStopped", got)
			}

			s.attached.Done()
			if closeErr := <-teardownDone; closeErr != nil {
				t.Fatalf("teardownWithState err = %v", closeErr)
			}
		})
	})

	t.Run("failPreparation latches real failure before teardown and keeps cleanup error orthogonal", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			s, err := NewSession(SessionRequest{Capability: capLink, Connectivity: ConnectivityRelayOnly}, Dependencies{})
			if err != nil {
				t.Fatal(err)
			}
			metrics := downloadmetrics.Prepare(time.Now)
			obs := newObservation(task.Control{}, false, metrics)
			s.mu.Lock()
			s.observation = obs
			s.metrics = metrics
			s.mu.Unlock()

			step := obs.failCode(stepInvalidRequest, FailureCapabilityInvalid, relayset.ErrReceiverDescriptorAuthentication)
			s.attached.Add(1)

			waiterErr := make(chan error, 1)
			go func() {
				_, _, callErr := s.beginOperation(context.Background())
				waiterErr <- callErr
			}()
			synctest.Wait()

			completedCh := make(chan task.Completion[SessionResult], 1)
			go func() {
				completedCh <- s.failPreparation(nil, step, obs, metrics)
			}()
			synctest.Wait()

			if got := <-waiterErr; !errors.Is(got, relayset.ErrReceiverDescriptorAuthentication) || errors.Is(got, ErrSessionClosed) {
				t.Fatalf("failPreparation waiter err = %v, want ErrReceiverDescriptorAuthentication", got)
			}
			if snap := s.Snapshot(); snap.State != SessionFailed || !errors.Is(snap.Err, relayset.ErrReceiverDescriptorAuthentication) {
				t.Fatalf("snapshot during failPreparation teardown = %+v", snap)
			}

			cleanupErr := errors.New("native close failed")
			obs.recordRuntimeCleanup(cleanupErr)
			s.attached.Done()

			completed := <-completedCh
			if completed.Outcome != task.OutcomeFailed || completed.FailureClass != task.FailureUsage ||
				!errors.Is(completed.Err, relayset.ErrReceiverDescriptorAuthentication) || errors.Is(completed.Err, cleanupErr) ||
				!errors.Is(completed.CleanupError, cleanupErr) || completed.CleanupClass != task.FailureLocal ||
				!completed.Settlement.Valid() {
				t.Fatalf("failPreparation completion = %+v, want orthogonal usage primary + local cleanup", completed)
			}
			if snap := s.Snapshot(); snap.State != SessionFailed || !errors.Is(snap.Err, relayset.ErrReceiverDescriptorAuthentication) || errors.Is(snap.Err, cleanupErr) {
				t.Fatalf("final snapshot after cleanup failure = %+v, want primary failure preserved", snap)
			}
		})
	})

	t.Run("failPreparation on pure caller cancel with cleanup failure leaves Err nil", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			s, err := NewSession(SessionRequest{Capability: capLink, Connectivity: ConnectivityRelayOnly}, Dependencies{})
			if err != nil {
				t.Fatal(err)
			}
			metrics := downloadmetrics.Prepare(time.Now)
			obs := newObservation(task.Control{}, false, metrics)
			s.mu.Lock()
			s.observation = obs
			s.metrics = metrics
			s.mu.Unlock()

			cleanupErr := errors.New("native close failed")
			obs.recordRuntimeCleanup(cleanupErr)
			completed := s.failPreparation(context.Canceled, stepLocalFailure, obs, metrics)
			if completed.Outcome != task.OutcomeFailed || completed.FailureClass != task.FailureLocal ||
				completed.Err != nil || !errors.Is(completed.CleanupError, cleanupErr) ||
				completed.CleanupClass != task.FailureLocal || !completed.Settlement.Valid() {
				t.Fatalf("cancel+cleanup failPreparation = %+v, want cleanup-only local failure", completed)
			}
		})
	})

	t.Run("concurrent caller cancel before teardown returns ErrSessionClosed", func(t *testing.T) {
		s, err := NewSession(SessionRequest{Capability: capLink, Connectivity: ConnectivityRelayOnly}, Dependencies{})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = s.teardown() }()

		s.mu.Lock()
		s.state = SessionConnected
		s.signalReadyLocked()
		s.mu.Unlock()

		// Simulate context.AfterFunc(ctx, s.cancel) firing before teardownWithState locks s.mu.
		s.cancel()
		for range 16 {
			if _, _, got := s.beginOperation(context.Background()); !errors.Is(got, ErrSessionClosed) {
				t.Fatalf("beginOperation after lifetime cancel = %v, want ErrSessionClosed", got)
			}
		}
	})
}

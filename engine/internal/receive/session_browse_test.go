package receive

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/windshare/windshare/core/catalog"
)

func TestSessionBrowseCommitBoundaryRegressions(t *testing.T) {
	ctx := context.Background()
	capLink := validSessionCapability(t)

	t.Run("cross-generation update without forceRefresh replaces stale parked cursor and stays O(1)", func(t *testing.T) {
		s, err := NewSession(SessionRequest{Capability: capLink, Connectivity: ConnectivityRelayOnly}, Dependencies{})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = s.teardown() }()

		var dir catalog.DirectoryID
		dir[0] = 0x81
		var gen1, gen2 catalog.DirectoryGeneration
		gen1[0], gen2[0] = 0x11, 0x22
		pages1 := makeMultiPageCatalogFixtureWithGeneration(t, dir, gen1, 6)
		pages2 := makeMultiPageCatalogFixtureWithGeneration(t, dir, gen2, 6)

		// Tight 2-page window so reaching page 3 evicts page 0 while parking G1@4.
		s.browse.SetMaxBytes(pages1[0].EstimatedMemoryBytes() * 2)
		var mu sync.Mutex
		currentPages := pages1
		opener := &dynamicBrowseOpener{
			pagesFor: func(d catalog.DirectoryID) ([]catalog.CatalogPage, bool) {
				if d != dir {
					return nil, false
				}
				mu.Lock()
				defer mu.Unlock()
				return currentPages, true
			},
		}
		prefetch := newFakeBrowsePrefetchSink()
		prefetch.RecordPrefetchedDirectory(dir, pages1)

		for want := uint32(0); want <= 3; want++ {
			if _, err := s.listDirectoryPage(ctx, opener, prefetch, dir, want, false); err != nil {
				t.Fatalf("G1 page %d: %v", want, err)
			}
		}
		if opener.opens.Load() != 1 || opener.closeCalls.Load() != 0 {
			t.Fatalf("after G1 pages 0..3: opens=%d closes=%d, want 1/0", opener.opens.Load(), opener.closeCalls.Load())
		}

		// Sender rotates to G2; user returns to evicted page 0 (forceRefresh=false).
		mu.Lock()
		currentPages = pages2
		mu.Unlock()
		got0, err := s.listDirectoryPage(ctx, opener, prefetch, dir, 0, false)
		if err != nil || got0.Generation != gen2 || got0.PageIndex != 0 {
			t.Fatalf("G2 page 0 = (%+v, %v)", got0, err)
		}
		if opener.closeCalls.Load() != 1 {
			t.Fatalf("stale G1@4 cursor was not closed on G2 transition: closes=%d", opener.closeCalls.Load())
		}
		if _, exists := prefetch.dirs[dir]; exists {
			t.Fatal("stale G1 prefetch was not invalidated on G2 page 0")
		}

		// Stepping forward 1..5 must reuse G2 cursor in O(1) without ever hitting stale G1@4.
		nextsBefore := opener.nextCalls.Load()
		opensBefore := opener.opens.Load()
		for want := uint32(1); want <= 5; want++ {
			got, err := s.listDirectoryPage(ctx, opener, prefetch, dir, want, false)
			if err != nil || got.Generation != gen2 || got.PageIndex != want {
				t.Fatalf("G2 page %d = (%+v, %v)", want, got, err)
			}
		}
		if opener.opens.Load() != opensBefore || opener.nextCalls.Load()-nextsBefore != 5 {
			t.Fatalf("G2 forward paging did not stay O(1): opensDelta=%d nextsDelta=%d, want 0/5",
				opener.opens.Load()-opensBefore, opener.nextCalls.Load()-nextsBefore)
		}
		if opener.opens.Load() != opener.closeCalls.Load() {
			t.Fatalf("cursor leak: opens=%d closes=%d", opener.opens.Load(), opener.closeCalls.Load())
		}
	})

	t.Run("same-generation wide directory back-navigation to evicted prefix stays O(1)", func(t *testing.T) {
		s, err := NewSession(SessionRequest{Capability: capLink, Connectivity: ConnectivityRelayOnly}, Dependencies{})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = s.teardown() }()

		var dir catalog.DirectoryID
		dir[0] = 0x82
		pages := makeMultiPageCatalogFixture(t, dir, 8)
		// 2-page window: browsing 0..5 evicts pages 0..3 while parking cursor at nextIndex=6.
		s.browse.SetMaxBytes(pages[0].EstimatedMemoryBytes() * 2)
		opener := &fakeBrowseOpener{pagesByDir: map[catalog.DirectoryID][]catalog.CatalogPage{dir: pages}}

		for want := uint32(0); want <= 5; want++ {
			if _, err := s.listDirectoryPage(ctx, opener, nil, dir, want, false); err != nil {
				t.Fatalf("initial page %d: %v", want, err)
			}
		}
		if opener.opens.Load() != 1 || opener.nextCalls.Load() != 6 {
			t.Fatalf("after pages 0..5: opens=%d nexts=%d, want 1/6", opener.opens.Load(), opener.nextCalls.Load())
		}

		// Return to evicted page 0, then step sequentially 1 -> 2 -> 3.
		if got, err := s.listDirectoryPage(ctx, opener, nil, dir, 0, false); err != nil || got.PageIndex != 0 {
			t.Fatalf("back to page 0 = (%+v, %v)", got, err)
		}
		if opener.closeCalls.Load() != 1 {
			t.Fatalf("old far-ahead cursor @6 was not closed when active cursor @1 committed: closes=%d", opener.closeCalls.Load())
		}
		opensAfterBack := opener.opens.Load()
		nextsAfterBack := opener.nextCalls.Load()
		for want := uint32(1); want <= 3; want++ {
			if got, err := s.listDirectoryPage(ctx, opener, nil, dir, want, false); err != nil || got.PageIndex != want {
				t.Fatalf("post-back page %d = (%+v, %v)", want, got, err)
			}
		}
		if opener.opens.Load() != opensAfterBack || opener.nextCalls.Load()-nextsAfterBack != 3 {
			t.Fatalf("same-gen back-navigation degraded from O(1): opensDelta=%d nextsDelta=%d, want 0/3",
				opener.opens.Load()-opensAfterBack, opener.nextCalls.Load()-nextsAfterBack)
		}
		_ = s.teardown()
		if opener.opens.Load() != opener.closeCalls.Load() {
			t.Fatalf("cursor leak: opens=%d closes=%d", opener.opens.Load(), opener.closeCalls.Load())
		}
	})

	t.Run("canceled request returning after cursor.Next does not overwrite newer refresh state", func(t *testing.T) {
		s, err := NewSession(SessionRequest{Capability: capLink, Connectivity: ConnectivityRelayOnly}, Dependencies{})
		if err != nil {
			t.Fatal(err)
		}

		var dir catalog.DirectoryID
		dir[0] = 0x83
		var gen1, gen2 catalog.DirectoryGeneration
		gen1[0], gen2[0] = 0x31, 0x32
		pages1 := makeMultiPageCatalogFixtureWithGeneration(t, dir, gen1, 6)
		pages2 := makeMultiPageCatalogFixtureWithGeneration(t, dir, gen2, 4)

		var mu sync.Mutex
		currentPages := pages1
		r1ReturnedPage4 := make(chan struct{})
		releaseR1Commit := make(chan struct{})
		var gateOnce sync.Once

		opener := &dynamicBrowseOpener{
			pagesFor: func(d catalog.DirectoryID) ([]catalog.CatalogPage, bool) {
				if d != dir {
					return nil, false
				}
				mu.Lock()
				defer mu.Unlock()
				return currentPages, true
			},
			nextHook: func(_ context.Context, d catalog.DirectoryID, idx int) error {
				if d == dir && idx == 4 {
					var gated bool
					gateOnce.Do(func() {
						gated = true
						close(r1ReturnedPage4)
					})
					if gated {
						// Wait until R2 cancels R1 and commits G2, then return nil as if
						// cursor.Next had just delivered page 4 before observing cancellation.
						<-releaseR1Commit
					}
				}
				return nil
			},
		}
		prefetch := newFakeBrowsePrefetchSink()

		ctx1, cancel1 := context.WithCancel(ctx)
		r1ErrCh := make(chan error, 1)
		go func() {
			_, callErr := s.listDirectoryPage(ctx1, opener, prefetch, dir, 4, false)
			r1ErrCh <- callErr
		}()
		<-r1ReturnedPage4

		// Cancel R1 and run R2 (G2, page=0, forceRefresh=true) to completion first.
		cancel1()
		mu.Lock()
		currentPages = pages2
		mu.Unlock()
		gotG2, err := s.listDirectoryPage(ctx, opener, prefetch, dir, 0, true)
		if err != nil || gotG2.Generation != gen2 || gotG2.PageIndex != 0 {
			t.Fatalf("R2 forceRefresh G2 page 0 = (%+v, %v)", gotG2, err)
		}
		// Seed complete G2 prefetch so we also verify R1 cannot invalidate it.
		prefetch.RecordPrefetchedDirectory(dir, pages2)

		close(releaseR1Commit)
		if r1Err := <-r1ErrCh; !errors.Is(r1Err, context.Canceled) {
			t.Fatalf("canceled R1 err = %v, want context.Canceled", r1Err)
		}

		// Verify G2 cache, G2 prefetch, and G2@1 cursor are all intact.
		if cached0, ok := s.browse.Get(dir, 0); !ok || cached0.Generation() != gen2 {
			t.Fatalf("G2 page 0 cache clobbered: ok=%v gen=%x", ok, cached0.Generation())
		}
		if _, staleCached := s.browse.Get(dir, 1); staleCached {
			t.Fatal("stale G1 page 1 leaked into browse cache")
		}
		if prefetch.invalidations != 0 || len(prefetch.dirs[dir]) != len(pages2) {
			t.Fatalf("G2 prefetch disturbed by canceled R1: invalidations=%d len=%d",
				prefetch.invalidations, len(prefetch.dirs[dir]))
		}
		opensBeforeNext := opener.opens.Load()
		nextsBeforeNext := opener.nextCalls.Load()
		gotG2Page1, err := s.listDirectoryPage(ctx, opener, prefetch, dir, 1, false)
		if err != nil || gotG2Page1.Generation != gen2 || gotG2Page1.PageIndex != 1 {
			t.Fatalf("post-race G2 page 1 = (%+v, %v)", gotG2Page1, err)
		}
		if opener.opens.Load() != opensBeforeNext || opener.nextCalls.Load()-nextsBeforeNext != 1 {
			t.Fatalf("G2@1 cursor was evicted by canceled R1: opensDelta=%d nextsDelta=%d, want 0/1",
				opener.opens.Load()-opensBeforeNext, opener.nextCalls.Load()-nextsBeforeNext)
		}

		_ = s.teardown()
		if opener.opens.Load() != opener.closeCalls.Load() {
			t.Fatalf("cursor leak: opens=%d closes=%d", opener.opens.Load(), opener.closeCalls.Load())
		}
	})

	t.Run("uncanceled older request finishing after newer forceRefresh preserves refreshed state and returns its page", func(t *testing.T) {
		s, err := NewSession(SessionRequest{Capability: capLink, Connectivity: ConnectivityRelayOnly}, Dependencies{})
		if err != nil {
			t.Fatal(err)
		}

		var dir catalog.DirectoryID
		dir[0] = 0x84
		var gen1, gen2 catalog.DirectoryGeneration
		gen1[0], gen2[0] = 0x41, 0x42
		pages1 := makeMultiPageCatalogFixtureWithGeneration(t, dir, gen1, 6)
		pages2 := makeMultiPageCatalogFixtureWithGeneration(t, dir, gen2, 4)

		var mu sync.Mutex
		currentPages := pages1
		r1AtPage4 := make(chan struct{})
		releaseR1 := make(chan struct{})
		var gateOnce sync.Once

		opener := &dynamicBrowseOpener{
			pagesFor: func(d catalog.DirectoryID) ([]catalog.CatalogPage, bool) {
				if d != dir {
					return nil, false
				}
				mu.Lock()
				defer mu.Unlock()
				return currentPages, true
			},
			nextHook: func(_ context.Context, d catalog.DirectoryID, idx int) error {
				if d == dir && idx == 4 {
					var gated bool
					gateOnce.Do(func() {
						gated = true
						close(r1AtPage4)
					})
					if gated {
						<-releaseR1
					}
				}
				return nil
			},
		}
		prefetch := newFakeBrowsePrefetchSink()

		type browseOutcome struct {
			page DirectoryPage
			err  error
		}
		r1Ch := make(chan browseOutcome, 1)
		go func() {
			p, e := s.listDirectoryPage(ctx, opener, prefetch, dir, 4, false)
			r1Ch <- browseOutcome{page: p, err: e}
		}()
		<-r1AtPage4

		// Without canceling R1, R2 performs forceRefresh and commits G2:page0 + G2@1.
		mu.Lock()
		currentPages = pages2
		mu.Unlock()
		if got, err := s.listDirectoryPage(ctx, opener, prefetch, dir, 0, true); err != nil || got.Generation != gen2 {
			t.Fatalf("R2 forceRefresh = (%+v, %v)", got, err)
		}
		prefetch.RecordPrefetchedDirectory(dir, pages2)

		close(releaseR1)
		r1 := <-r1Ch
		if r1.err != nil || r1.page.Generation != gen1 || r1.page.PageIndex != 4 {
			t.Fatalf("uncanceled R1 should still return its fetched page cleanly: got (%+v, %v)", r1.page, r1.err)
		}
		if cached0, ok := s.browse.Get(dir, 0); !ok || cached0.Generation() != gen2 {
			t.Fatalf("G2 page 0 cache overwritten by uncanceled stale R1: ok=%v gen=%x", ok, cached0.Generation())
		}
		if _, staleCached := s.browse.Get(dir, 4); staleCached {
			t.Fatal("stale G1 page 4 leaked into cache")
		}
		if prefetch.invalidations != 0 || len(prefetch.dirs[dir]) != len(pages2) {
			t.Fatalf("G2 prefetch disturbed by uncanceled stale R1: invalidations=%d", prefetch.invalidations)
		}
		opensBefore := opener.opens.Load()
		nextsBefore := opener.nextCalls.Load()
		if got1, err := s.listDirectoryPage(ctx, opener, prefetch, dir, 1, false); err != nil || got1.Generation != gen2 || got1.PageIndex != 1 {
			t.Fatalf("G2 page 1 after uncanceled stale R1 = (%+v, %v)", got1, err)
		}
		if opener.opens.Load() != opensBefore || opener.nextCalls.Load()-nextsBefore != 1 {
			t.Fatalf("G2@1 cursor was evicted by uncanceled stale R1: opensDelta=%d nextsDelta=%d",
				opener.opens.Load()-opensBefore, opener.nextCalls.Load()-nextsBefore)
		}

		_ = s.teardown()
		if opener.opens.Load() != opener.closeCalls.Load() {
			t.Fatalf("cursor leak: opens=%d closes=%d", opener.opens.Load(), opener.closeCalls.Load())
		}
	})

	t.Run("seeded handshake root preload hits cache with zero live opens while forceRefresh still fetches live", func(t *testing.T) {
		s, err := NewSession(SessionRequest{Capability: capLink, Connectivity: ConnectivityRelayOnly}, Dependencies{})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = s.teardown() }()

		var root catalog.DirectoryID
		root[0] = 0x99
		preloaded := makeTestCatalogPage(t, root, 0, "photos", true)
		if !s.browse.SeedPage(preloaded) {
			t.Fatal("seed browse cache returned false")
		}

		var refreshedGen catalog.DirectoryGeneration
		refreshedGen[0] = 0x02
		refreshed := makeMultiPageCatalogFixtureWithGeneration(t, root, refreshedGen, 1)[0]
		opener := &fakeBrowseOpener{pagesByDir: map[catalog.DirectoryID][]catalog.CatalogPage{root: {refreshed}}}

		got, err := s.listDirectoryPage(ctx, opener, nil, root, 0, false)
		if err != nil || len(got.Entries) != 1 || got.Entries[0].Name() != "photos" {
			t.Fatalf("cached root page = (%+v, %v)", got, err)
		}
		if opener.opens.Load() != 0 {
			t.Fatalf("preloaded root browse opened live cursor %d times, want 0", opener.opens.Load())
		}

		gotLive, err := s.listDirectoryPage(ctx, opener, nil, root, 0, true)
		if err != nil || gotLive.Generation != refreshedGen || len(gotLive.Entries) != 1 || gotLive.Entries[0].Name() != "item-000.bin" {
			t.Fatalf("forceRefresh root page = (%+v, %v)", gotLive, err)
		}
		if opener.opens.Load() != 1 {
			t.Fatalf("forceRefresh opened live cursor %d times, want 1", opener.opens.Load())
		}
	})

	t.Run("same-generation equivocation across LRU eviction returns ErrPageSequence without poisoning cache or prefetch", func(t *testing.T) {
		s, err := NewSession(SessionRequest{Capability: capLink, Connectivity: ConnectivityRelayOnly}, Dependencies{})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = s.teardown() }()

		var dir catalog.DirectoryID
		dir[0] = 0x85
		var gen catalog.DirectoryGeneration
		gen[0] = 0x61
		forkA := makeMultiPageCatalogFixtureWithGeneration(t, dir, gen, 3)

		// Build a conflicting fork B under the exact same DirectoryGeneration.
		var inst catalog.ShareInstance
		inst[0] = 0x55
		var fid catalog.FileID
		fid[0], fid[1], fid[2] = 0x99, dir[0], gen[0]
		entryB, err := catalog.NewFileEntry(fid, "equivocated-000.bin", 2048, catalog.ModifiedTime{})
		if err != nil {
			t.Fatal(err)
		}
		page0B, _, err := catalog.NewCatalogPage(catalog.CatalogPageSpec{
			ShareInstance: inst,
			DirectoryID:   dir,
			Generation:    gen,
			PageIndex:     0,
			PageCount:     3,
			Entries:       []catalog.Entry{entryB},
		})
		if err != nil {
			t.Fatal(err)
		}

		// 1-page cache window so stepping 0 -> 1 evicts page 0 while retaining page 1 and cursor@2.
		s.browse.SetMaxBytes(forkA[0].EstimatedMemoryBytes())
		var mu sync.Mutex
		currentPages := forkA
		opener := &dynamicBrowseOpener{
			pagesFor: func(d catalog.DirectoryID) ([]catalog.CatalogPage, bool) {
				if d != dir {
					return nil, false
				}
				mu.Lock()
				defer mu.Unlock()
				return currentPages, true
			},
		}
		prefetch := newFakeBrowsePrefetchSink()

		if _, err := s.listDirectoryPage(ctx, opener, prefetch, dir, 0, false); err != nil {
			t.Fatalf("forkA page 0: %v", err)
		}
		if _, err := s.listDirectoryPage(ctx, opener, prefetch, dir, 1, false); err != nil {
			t.Fatalf("forkA page 1: %v", err)
		}

		// Equivocating sender serves page0B under the same generation G when rewinding to page 0.
		mu.Lock()
		currentPages = []catalog.CatalogPage{page0B}
		mu.Unlock()
		if _, err := s.listDirectoryPage(ctx, opener, prefetch, dir, 0, false); !errors.Is(err, catalog.ErrPageSequence) {
			t.Fatalf("equivocated page 0 err = %v, want catalog.ErrPageSequence", err)
		}
		if _, exists := prefetch.dirs[dir]; exists {
			t.Fatal("equivocated browse poisoned prefetch")
		}
		// Existing fork A page 1 and parked cursor@2 remain usable.
		if got1, ok := s.browse.Get(dir, 1); !ok || got1.Commitment() != forkA[1].Commitment() {
			t.Fatalf("forkA page 1 disturbed after equivocation rejection: ok=%v", ok)
		}
		got2, err := s.listDirectoryPage(ctx, opener, prefetch, dir, 2, false)
		if err != nil || got2.PageIndex != 2 || got2.Generation != gen {
			t.Fatalf("forkA page 2 via surviving cursor@2 = (%+v, %v)", got2, err)
		}
		_ = s.teardown()
		if opener.opens.Load() != opener.closeCalls.Load() {
			t.Fatalf("cursor leak: opens=%d closes=%d", opener.opens.Load(), opener.closeCalls.Load())
		}
	})
}

type dynamicBrowseOpener struct {
	pagesFor   func(catalog.DirectoryID) ([]catalog.CatalogPage, bool)
	nextHook   func(context.Context, catalog.DirectoryID, int) error
	opens      atomic.Int32
	nextCalls  atomic.Int32
	closeCalls atomic.Int32
}

func (o *dynamicBrowseOpener) OpenDirectoryPagesLive(_ context.Context, dir catalog.DirectoryID) (catalog.DirectoryPageCursor, error) {
	o.opens.Add(1)
	pages, ok := o.pagesFor(dir)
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

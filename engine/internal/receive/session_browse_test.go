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

	t.Run("late-page forceRefresh bounds prefix retention preserves window and isolates failures", func(t *testing.T) {
		s, err := NewSession(SessionRequest{Capability: capLink, Connectivity: ConnectivityRelayOnly}, Dependencies{})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = s.teardown() }()

		var dir catalog.DirectoryID
		dir[0] = 0x86
		var gen1, gen2 catalog.DirectoryGeneration
		gen1[0], gen2[0] = 0x71, 0x72
		pages1 := makeMultiPageCatalogFixtureWithGeneration(t, dir, gen1, 10)
		pages2 := makeMultiPageCatalogFixtureWithGeneration(t, dir, gen2, 10)

		// 2-page window so refreshing at page 7 forces prefix eviction of pages 0..5.
		s.browse.SetMaxBytes(pages1[0].EstimatedMemoryBytes() * 2)

		var mu sync.Mutex
		currentPages := pages1
		var failAtPage5 atomic.Bool
		opener := &dynamicBrowseOpener{
			pagesFor: func(d catalog.DirectoryID) ([]catalog.CatalogPage, bool) {
				if d != dir {
					return nil, false
				}
				mu.Lock()
				defer mu.Unlock()
				return currentPages, true
			},
			nextHook: func(_ context.Context, _ catalog.DirectoryID, idx int) error {
				if idx == 5 && failAtPage5.Load() {
					return errors.New("transient mid-refresh failure")
				}
				return nil
			},
		}
		prefetch := newFakeBrowsePrefetchSink()
		prefetch.RecordPrefetchedDirectory(dir, pages1)

		for want := range uint32(8) {
			if _, err := s.listDirectoryPage(ctx, opener, prefetch, dir, want, false); err != nil {
				t.Fatalf("G1 page %d: %v", want, err)
			}
		}

		// Failed late forceRefresh leaves G1 window [6, 7], parked cursor@8, and prefetch intact.
		failAtPage5.Store(true)
		if _, err := s.listDirectoryPage(ctx, opener, prefetch, dir, 7, true); err == nil {
			t.Fatal("expected failed mid-refresh at page 5")
		}
		if _, exists := prefetch.dirs[dir]; !exists {
			t.Fatal("failed late forceRefresh invalidated prefetch")
		}
		nextsBefore := opener.nextCalls.Load()
		if got6, err := s.listDirectoryPage(ctx, opener, prefetch, dir, 6, false); err != nil || got6.Generation != gen1 {
			t.Fatalf("cached G1 page 6 after failed refresh = (%+v, %v)", got6, err)
		}
		if opener.nextCalls.Load() != nextsBefore {
			t.Fatalf("G1 page 6 should still hit cache after failed refresh: delta=%d", opener.nextCalls.Load()-nextsBefore)
		}

		// Successful cross-generation late forceRefresh at page 7 commits G2 window [6, 7],
		// invalidates G1 prefetch, parks G2 cursor@8, and preserves G2 page-0 anchor.
		failAtPage5.Store(false)
		mu.Lock()
		currentPages = pages2
		mu.Unlock()
		got7, err := s.listDirectoryPage(ctx, opener, prefetch, dir, 7, true)
		if err != nil || got7.Generation != gen2 || got7.PageIndex != 7 {
			t.Fatalf("G2 late forceRefresh page 7 = (%+v, %v)", got7, err)
		}
		if _, exists := prefetch.dirs[dir]; exists {
			t.Fatal("cross-generation late forceRefresh failed to invalidate G1 prefetch")
		}
		nextsAfterRefresh := opener.nextCalls.Load()
		if got6, err := s.listDirectoryPage(ctx, opener, prefetch, dir, 6, false); err != nil || got6.Generation != gen2 || got6.PageIndex != 6 {
			t.Fatalf("G2 trailing window page 6 = (%+v, %v)", got6, err)
		}
		if opener.nextCalls.Load() != nextsAfterRefresh {
			t.Fatalf("G2 page 6 should hit trailing window in 0 RPC, got %d fetches", opener.nextCalls.Load()-nextsAfterRefresh)
		}
		opensBefore8 := opener.opens.Load()
		nextsBefore8 := opener.nextCalls.Load()
		if got8, err := s.listDirectoryPage(ctx, opener, prefetch, dir, 8, false); err != nil || got8.Generation != gen2 || got8.PageIndex != 8 {
			t.Fatalf("G2 forward page 8 = (%+v, %v)", got8, err)
		}
		if opener.opens.Load() != opensBefore8 || opener.nextCalls.Load()-nextsBefore8 != 1 {
			t.Fatalf("G2 page 8 did not reuse refreshed cursor in 1 RPC: opensDelta=%d nextsDelta=%d",
				opener.opens.Load()-opensBefore8, opener.nextCalls.Load()-nextsBefore8)
		}

		// Rewinding to evicted G2 page 0 with an equivocated G2 page 0 is still rejected.
		var inst catalog.ShareInstance
		inst[0] = 0x55
		var fid catalog.FileID
		fid[0], fid[1], fid[2] = 0xAA, dir[0], gen2[0]
		badEntry, err := catalog.NewFileEntry(fid, "fork-g2-000.bin", 4096, catalog.ModifiedTime{})
		if err != nil {
			t.Fatal(err)
		}
		badPage0, _, err := catalog.NewCatalogPage(catalog.CatalogPageSpec{
			ShareInstance: inst,
			DirectoryID:   dir,
			Generation:    gen2,
			PageIndex:     0,
			PageCount:     10,
			Entries:       []catalog.Entry{badEntry},
		})
		if err != nil {
			t.Fatal(err)
		}
		mu.Lock()
		currentPages = []catalog.CatalogPage{badPage0}
		mu.Unlock()
		if _, err := s.listDirectoryPage(ctx, opener, prefetch, dir, 0, false); !errors.Is(err, catalog.ErrPageSequence) {
			t.Fatalf("equivocated G2 page 0 after late refresh err = %v, want ErrPageSequence", err)
		}

		_ = s.teardown()
		if opener.opens.Load() != opener.closeCalls.Load() {
			t.Fatalf("cursor leak: opens=%d closes=%d", opener.opens.Load(), opener.closeCalls.Load())
		}
	})

	t.Run("same-generation late forceRefresh rejects mid-chain fork before reading full suffix", func(t *testing.T) {
		s, err := NewSession(SessionRequest{Capability: capLink, Connectivity: ConnectivityRelayOnly}, Dependencies{})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = s.teardown() }()

		var dir catalog.DirectoryID
		dir[0] = 0x87
		var gen catalog.DirectoryGeneration
		gen[0] = 0x73
		honest := makeMultiPageCatalogFixtureWithGeneration(t, dir, gen, 8)

		// Build a same-generation fork with identical page 0 commitment, diverging at page 1..7.
		fork := make([]catalog.CatalogPage, len(honest))
		fork[0] = honest[0]
		prev := fork[0].Commitment()
		for idx := uint32(1); idx < uint32(len(honest)); idx++ {
			var fid catalog.FileID
			fid[0], fid[1], fid[2] = 0xBB, dir[0], byte(idx+1)
			entry, err := catalog.NewFileEntry(fid, honest[idx].Entries()[0].Name(), 9999, catalog.ModifiedTime{})
			if err != nil {
				t.Fatal(err)
			}
			page, _, err := catalog.NewCatalogPage(catalog.CatalogPageSpec{
				ShareInstance: honest[0].ShareInstance(),
				DirectoryID:   dir,
				Generation:    gen,
				PageIndex:     idx,
				PageCount:     uint32(len(honest)),
				Previous:      prev,
				Entries:       []catalog.Entry{entry},
			})
			if err != nil {
				t.Fatal(err)
			}
			fork[idx] = page
			prev = page.Commitment()
		}

		// 2-page window: browse honest 0..2 so cache holds [1, 2] and cursor parks at 3.
		s.browse.SetMaxBytes(honest[0].EstimatedMemoryBytes() * 2)
		var mu sync.Mutex
		currentPages := honest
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
		for want := range uint32(3) {
			if _, err := s.listDirectoryPage(ctx, opener, nil, dir, want, false); err != nil {
				t.Fatalf("honest page %d: %v", want, err)
			}
		}

		mu.Lock()
		currentPages = fork
		mu.Unlock()
		nextsBefore := opener.nextCalls.Load()
		if _, err := s.listDirectoryPage(ctx, opener, nil, dir, 7, true); !errors.Is(err, catalog.ErrPageSequence) {
			t.Fatalf("mid-chain fork late forceRefresh err = %v, want ErrPageSequence", err)
		}
		if readCount := opener.nextCalls.Load() - nextsBefore; readCount >= int32(len(fork)) {
			t.Fatalf("mid-chain fork scanned %d pages, want fail-fast before reading all %d", readCount, len(fork))
		}
		// Honest cached page 2 and parked cursor@3 remain usable.
		mu.Lock()
		currentPages = honest
		mu.Unlock()
		if got2, ok := s.browse.Get(dir, 2); !ok || got2.Commitment() != honest[2].Commitment() {
			t.Fatalf("honest page 2 disturbed after mid-chain fork rejection: ok=%v", ok)
		}
		opensBefore3 := opener.opens.Load()
		nextsBefore3 := opener.nextCalls.Load()
		if got3, err := s.listDirectoryPage(ctx, opener, nil, dir, 3, false); err != nil || got3.PageIndex != 3 {
			t.Fatalf("honest page 3 via surviving cursor = (%+v, %v)", got3, err)
		}
		if opener.opens.Load() != opensBefore3 || opener.nextCalls.Load()-nextsBefore3 != 1 {
			t.Fatalf("surviving cursor@3 was disturbed: opensDelta=%d nextsDelta=%d",
				opener.opens.Load()-opensBefore3, opener.nextCalls.Load()-nextsBefore3)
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

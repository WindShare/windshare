package catalogflow

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/windshare/windshare/core/catalog"
)

func multiPageSnapshot(
	t *testing.T,
	instance catalog.ShareInstance,
	directory catalog.DirectoryID,
	generationByte byte,
	pageCount int,
) catalog.DirectorySnapshot {
	t.Helper()
	generation := generationID(t, generationByte)
	pages := make([]catalog.CatalogPage, 0, pageCount)
	var previous catalog.PageCommitment
	for idx := range pageCount {
		var fid catalog.FileID
		fid[0] = generationByte
		fid[1] = byte(idx + 1)
		fid[2] = 0x5a
		entry, err := catalog.NewFileEntry(fid, fmt.Sprintf("file-%03d.bin", idx), uint64(idx+1), catalog.ModifiedTime{})
		if err != nil {
			t.Fatal(err)
		}
		page, _, err := catalog.NewCatalogPage(catalog.CatalogPageSpec{
			ShareInstance: instance,
			DirectoryID:   directory,
			Generation:    generation,
			PageIndex:     uint32(idx),
			PageCount:     uint32(pageCount),
			Previous:      previous,
			Entries:       []catalog.Entry{entry},
		})
		if err != nil {
			t.Fatal(err)
		}
		pages = append(pages, page)
		previous = page.Commitment()
	}
	snapshot, err := catalog.NewDirectorySnapshot(pages)
	if err != nil {
		t.Fatal(err)
	}
	return snapshot
}

func TestLoadDirectoryPipelinesMultiPageDirectoryWithinBoundedWindow(t *testing.T) {
	instance := shareInstance(t, 120)
	directory := directoryID(t, 121)
	snapshot := multiPageSnapshot(t, instance, directory, 122, 8)
	pages := snapshot.Pages()
	codec := newMemoryObjectCodec()

	var currentInflight atomic.Int32
	var peakInflight atomic.Int32
	firstWaveReady := make(chan struct{})
	releaseFirstWave := make(chan struct{})
	var firstWaveCount atomic.Int32
	var firstWaveOnce sync.Once

	transport := PageTransportFunc(func(ctx context.Context, request ListRequest) ([]byte, error) {
		n := currentInflight.Add(1)
		for {
			prev := peakInflight.Load()
			if n <= prev || peakInflight.CompareAndSwap(prev, n) {
				break
			}
		}
		defer currentInflight.Add(-1)

		idx := request.PageIndex()
		if idx >= 1 && idx <= 3 {
			if firstWaveCount.Add(1) == 3 {
				firstWaveOnce.Do(func() { close(firstWaveReady) })
			}
			select {
			case <-releaseFirstWave:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		return codec.LoadPagePayload(ctx, pages[idx])
	})

	client, err := NewClient(ClientConfig{
		ShareInstance:      instance,
		Transport:          transport,
		Verifier:           codec,
		MaxConcurrentLoads: 4,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	type result struct {
		snapshot catalog.DirectorySnapshot
		err      error
	}
	done := make(chan result, 1)
	go func() {
		loaded, loadErr := client.LoadDirectory(context.Background(), directory)
		done <- result{snapshot: loaded, err: loadErr}
	}()

	select {
	case <-firstWaveReady:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for 3 concurrent pipelined fetches, peak=%d", peakInflight.Load())
	}
	close(releaseFirstWave)

	res := <-done
	if res.err != nil {
		t.Fatalf("LoadDirectory failed: %v", res.err)
	}
	if peakInflight.Load() != 3 {
		t.Fatalf("peak concurrent page fetches = %d, want 3", peakInflight.Load())
	}
	if len(res.snapshot.Pages()) != 8 || res.snapshot.EntryCount() != 8 {
		t.Fatalf("loaded snapshot pages=%d entries=%d, want 8/8", len(res.snapshot.Pages()), res.snapshot.EntryCount())
	}
	client.mu.Lock()
	remainingInflightBytes := client.inflightBytes
	client.mu.Unlock()
	remainingActivePages := client.pageSlots.activeCount()
	if remainingInflightBytes != 0 || remainingActivePages != 0 {
		t.Fatalf("residual accounting inflightBytes=%d activeSlots=%d", remainingInflightBytes, remainingActivePages)
	}
}

func TestLoadDirectoryPipelineCancelsSiblingsAndReleasesInflightBytesOnConflict(t *testing.T) {
	for _, tc := range []struct {
		name      string
		buildBad1 func(t *testing.T, pages []catalog.CatalogPage) catalog.CatalogPage
	}{
		{
			name: "broken predecessor",
			buildBad1: func(t *testing.T, pages []catalog.CatalogPage) catalog.CatalogPage {
				wrongPrev, err := catalog.NewPageCommitment(bytes.Repeat([]byte{0xab}, catalog.PageCommitmentBytes))
				if err != nil {
					t.Fatal(err)
				}
				bad, _, err := catalog.NewCatalogPage(catalog.CatalogPageSpec{
					ShareInstance: pages[1].ShareInstance(),
					DirectoryID:   pages[1].DirectoryID(),
					Generation:    pages[1].Generation(),
					PageIndex:     1,
					PageCount:     pages[1].PageCount(),
					Previous:      wrongPrev,
					Entries:       pages[1].Entries(),
				})
				if err != nil {
					t.Fatal(err)
				}
				return bad
			},
		},
		{
			name: "mismatched page count",
			buildBad1: func(t *testing.T, pages []catalog.CatalogPage) catalog.CatalogPage {
				bad, _, err := catalog.NewCatalogPage(catalog.CatalogPageSpec{
					ShareInstance: pages[1].ShareInstance(),
					DirectoryID:   pages[1].DirectoryID(),
					Generation:    pages[1].Generation(),
					PageIndex:     1,
					PageCount:     pages[1].PageCount() + 1,
					Previous:      pages[0].Commitment(),
					Entries:       pages[1].Entries(),
				})
				if err != nil {
					t.Fatal(err)
				}
				return bad
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			instance := shareInstance(t, 130)
			directory := directoryID(t, 131)
			snapshot := multiPageSnapshot(t, instance, directory, 132, 6)
			pages := snapshot.Pages()
			badPage1 := tc.buildBad1(t, pages)
			codec := newMemoryObjectCodec()

			siblingsStarted := make(chan struct{})
			siblingsCancelled := make(chan struct{})
			var startedCount atomic.Int32
			var cancelledCount atomic.Int32
			releasePage1 := make(chan struct{})

			transport := PageTransportFunc(func(ctx context.Context, request ListRequest) ([]byte, error) {
				idx := request.PageIndex()
				switch idx {
				case 0:
					return codec.LoadPagePayload(ctx, pages[0])
				case 1:
					<-releasePage1
					return codec.LoadPagePayload(ctx, badPage1)
				default:
					if startedCount.Add(1) == 2 {
						close(siblingsStarted)
					}
					<-ctx.Done()
					if cancelledCount.Add(1) == 2 {
						close(siblingsCancelled)
					}
					return nil, ctx.Err()
				}
			})

			client, err := NewClient(ClientConfig{
				ShareInstance:      instance,
				Transport:          transport,
				Verifier:           codec,
				MaxConcurrentLoads: 4,
			})
			if err != nil {
				t.Fatal(err)
			}
			defer client.Close()

			loadErrCh := make(chan error, 1)
			go func() {
				_, loadErr := client.LoadDirectory(context.Background(), directory)
				loadErrCh <- loadErr
			}()

			select {
			case <-siblingsStarted:
			case <-time.After(2 * time.Second):
				t.Fatalf("siblings did not start concurrently")
			}
			close(releasePage1)

			select {
			case err := <-loadErrCh:
				if !errors.Is(err, ErrPageConflict) {
					t.Fatalf("LoadDirectory error = %v, want ErrPageConflict", err)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("LoadDirectory did not return after conflict")
			}
			select {
			case <-siblingsCancelled:
			case <-time.After(2 * time.Second):
				t.Fatalf("cancelled siblings = %d, want 2", cancelledCount.Load())
			}
			client.mu.Lock()
			remainingBytes := client.inflightBytes
			client.mu.Unlock()
			remainingActive := client.pageSlots.activeCount()
			if remainingBytes != 0 || remainingActive != 0 {
				t.Fatalf("residual accounting inflightBytes=%d activeSlots=%d", remainingBytes, remainingActive)
			}
		})
	}
}

func TestPageCursorPipeliningModesAndZeroSpeculationForPageZero(t *testing.T) {
	instance := shareInstance(t, 140)
	directory := directoryID(t, 141)
	snapshot := multiPageSnapshot(t, instance, directory, 142, 6)
	pages := snapshot.Pages()
	codec := newMemoryObjectCodec()

	t.Run("PageReadOnDemand issues zero speculative fetches", func(t *testing.T) {
		var calls atomic.Int32
		client, err := NewClient(ClientConfig{
			ShareInstance: instance,
			Transport: PageTransportFunc(func(ctx context.Context, request ListRequest) ([]byte, error) {
				calls.Add(1)
				return codec.LoadPagePayload(ctx, pages[request.PageIndex()])
			}),
			Verifier:           codec,
			MaxConcurrentLoads: 4,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer client.Close()

		cursor, err := client.OpenDirectoryPages(context.Background(), directory, catalog.PageReadOnDemand)
		if err != nil {
			t.Fatal(err)
		}
		defer cursor.Close()
		page0, ok, err := cursor.Next(context.Background())
		if err != nil || !ok || page0.PageIndex() != 0 || page0.PageCount() != 6 {
			t.Fatalf("page0 = (%+v, %v, %v)", page0, ok, err)
		}
		if calls.Load() != 1 {
			t.Fatalf("transport calls after page 0 with PageReadOnDemand = %d, want 1", calls.Load())
		}
	})

	t.Run("PageReadContinuous pipelines remaining pages within reserved window 3", func(t *testing.T) {
		var currentInflight, peakInflight atomic.Int32
		waveReady := make(chan struct{})
		releaseWave := make(chan struct{})
		var waveCount atomic.Int32
		var waveOnce sync.Once

		client, err := NewClient(ClientConfig{
			ShareInstance: instance,
			Transport: PageTransportFunc(func(ctx context.Context, request ListRequest) ([]byte, error) {
				n := currentInflight.Add(1)
				for {
					prev := peakInflight.Load()
					if n <= prev || peakInflight.CompareAndSwap(prev, n) {
						break
					}
				}
				defer currentInflight.Add(-1)

				idx := request.PageIndex()
				if idx >= 1 && idx <= 3 {
					if waveCount.Add(1) == 3 {
						waveOnce.Do(func() { close(waveReady) })
					}
					<-releaseWave
				}
				return codec.LoadPagePayload(ctx, pages[idx])
			}),
			Verifier:           codec,
			MaxConcurrentLoads: 4,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer client.Close()

		cursor, err := client.OpenDirectoryPages(context.Background(), directory, catalog.PageReadContinuous)
		if err != nil {
			t.Fatal(err)
		}
		defer cursor.Close()

		got0, ok, err := cursor.Next(context.Background())
		if err != nil || !ok || got0.PageIndex() != 0 {
			t.Fatalf("page 0 = (%v, %v)", ok, err)
		}
		select {
		case <-waveReady:
		case <-time.After(2 * time.Second):
			t.Fatal("full pipelining did not reach 3-way concurrency")
		}
		close(releaseWave)

		for want := uint32(1); want < 6; want++ {
			got, ok, err := cursor.Next(context.Background())
			if err != nil || !ok || got.PageIndex() != want {
				t.Fatalf("page %d = (%d, %v, %v)", want, got.PageIndex(), ok, err)
			}
		}
		if _, ok, err := cursor.Next(context.Background()); err != nil || ok {
			t.Fatalf("post-terminal Next = (%v, %v)", ok, err)
		}
		if peakInflight.Load() != 3 {
			t.Fatalf("peakInflight = %d, want 3", peakInflight.Load())
		}
	})
}

func TestPipelinedDirectoryDoesNotStarveConcurrentBrowse(t *testing.T) {
	instance := shareInstance(t, 150)
	wideDir := directoryID(t, 151)
	browseDir := directoryID(t, 152)
	widePages := multiPageSnapshot(t, instance, wideDir, 153, 8).Pages()
	browsePages := onePageSnapshot(t, instance, browseDir, 154, "readme.txt").Pages()
	codec := newMemoryObjectCodec()

	wideSaturated := make(chan struct{})
	releaseWide := make(chan struct{})
	var wideInflight atomic.Int32
	var saturatedOnce sync.Once

	var currentInflight, peakInflight atomic.Int32
	client, err := NewClient(ClientConfig{
		ShareInstance: instance,
		Transport: PageTransportFunc(func(ctx context.Context, request ListRequest) ([]byte, error) {
			n := currentInflight.Add(1)
			for {
				prev := peakInflight.Load()
				if n <= prev || peakInflight.CompareAndSwap(prev, n) {
					break
				}
			}
			defer currentInflight.Add(-1)

			if request.DirectoryID() == browseDir {
				return codec.LoadPagePayload(ctx, browsePages[0])
			}
			idx := request.PageIndex()
			if idx >= 1 && idx <= 3 {
				if wideInflight.Add(1) == 3 {
					saturatedOnce.Do(func() { close(wideSaturated) })
				}
				select {
				case <-releaseWide:
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}
			return codec.LoadPagePayload(ctx, widePages[idx])
		}),
		Verifier:           codec,
		MaxConcurrentLoads: 4,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	wideCursor, err := client.OpenDirectoryPages(context.Background(), wideDir, catalog.PageReadContinuous)
	if err != nil {
		t.Fatal(err)
	}
	defer wideCursor.Close()
	if _, ok, err := wideCursor.Next(context.Background()); err != nil || !ok {
		t.Fatalf("wide page 0 = (%v, %v)", ok, err)
	}
	select {
	case <-wideSaturated:
	case <-time.After(2 * time.Second):
		t.Fatal("wide directory did not saturate pipeline slots")
	}

	// While all 3 speculative slots are occupied by wideDir, an interactive Page 0
	// browse of browseDir must succeed immediately without ErrClientBudget.
	browseCursor, err := client.OpenDirectoryPages(context.Background(), browseDir, catalog.PageReadOnDemand)
	if err != nil {
		t.Fatal(err)
	}
	defer browseCursor.Close()
	browsePage, ok, err := browseCursor.Next(context.Background())
	if err != nil || !ok || browsePage.PageCount() != 1 {
		t.Fatalf("concurrent browse failed while wide pipeline was saturated: ok=%v err=%v", ok, err)
	}
	if peakInflight.Load() > 4 {
		t.Fatalf("combined wide pipeline + interactive browse exceeded sender worker cap: peak=%d", peakInflight.Load())
	}

	close(releaseWide)
	for want := uint32(1); want < 8; want++ {
		if _, ok, err := wideCursor.Next(context.Background()); err != nil || !ok {
			t.Fatalf("wide page %d = (%v, %v)", want, ok, err)
		}
	}
}

func TestPipelineBoundsWorkForHugePageCount(t *testing.T) {
	instance := shareInstance(t, 160)
	directory := directoryID(t, 161)
	entry, err := catalog.NewFileEntry(fileID(t, 162), "first.bin", 1, catalog.ModifiedTime{})
	if err != nil {
		t.Fatal(err)
	}
	hugePage0, _, err := catalog.NewCatalogPage(catalog.CatalogPageSpec{
		ShareInstance: instance,
		DirectoryID:   directory,
		Generation:    generationID(t, 163),
		PageIndex:     0,
		PageCount:     100_000,
		Entries:       []catalog.Entry{entry},
	})
	if err != nil {
		t.Fatal(err)
	}
	codec := newMemoryObjectCodec()

	t.Run("LoadDirectory fails immediately when PageCount exceeds MaxPagesPerDirectory", func(t *testing.T) {
		var calls atomic.Int32
		client, err := NewClient(ClientConfig{
			ShareInstance:        instance,
			MaxPagesPerDirectory: 2,
			MaxConcurrentLoads:   4,
			Transport: PageTransportFunc(func(ctx context.Context, _ ListRequest) ([]byte, error) {
				calls.Add(1)
				return codec.LoadPagePayload(ctx, hugePage0)
			}),
			Verifier: codec,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer client.Close()

		if _, err := client.LoadDirectory(context.Background(), directory); !errors.Is(err, ErrClientBudget) {
			t.Fatalf("huge page count LoadDirectory = %v, want ErrClientBudget", err)
		}
		if calls.Load() != 1 {
			t.Fatalf("transport calls = %d, want 1", calls.Load())
		}
	})

	t.Run("Cursor pipeline dispatches at most window pages ahead", func(t *testing.T) {
		var dispatched atomic.Int32
		waveDispatched := make(chan struct{})
		var waveOnce sync.Once
		client, err := NewClient(ClientConfig{
			ShareInstance:      instance,
			MaxConcurrentLoads: 4,
			Transport: PageTransportFunc(func(ctx context.Context, request ListRequest) ([]byte, error) {
				if request.PageIndex() == 0 {
					return codec.LoadPagePayload(ctx, hugePage0)
				}
				if dispatched.Add(1) == 3 {
					waveOnce.Do(func() { close(waveDispatched) })
				}
				<-ctx.Done()
				return nil, ctx.Err()
			}),
			Verifier: codec,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer client.Close()

		cursor, err := client.OpenDirectoryPages(context.Background(), directory, catalog.PageReadContinuous)
		if err != nil {
			t.Fatal(err)
		}
		if _, ok, err := cursor.Next(context.Background()); err != nil || !ok {
			t.Fatalf("page 0 = (%v, %v)", ok, err)
		}
		select {
		case <-waveDispatched:
		case <-time.After(2 * time.Second):
			t.Fatalf("dispatched = %d, want 3", dispatched.Load())
		}
		if dispatched.Load() != 3 {
			t.Fatalf("pipeline exceeded window bound: dispatched=%d, want 3", dispatched.Load())
		}
		if err := cursor.Close(); err != nil {
			t.Fatal(err)
		}
	})
}

func TestPausedPipelinedCursorsDoNotExhaustClientConcurrencyBudget(t *testing.T) {
	instance := shareInstance(t, 170)
	codec := newMemoryObjectCodec()
	pagesByDir := make(map[catalog.DirectoryID][]catalog.CatalogPage)
	dirs := make([]catalog.DirectoryID, 5)
	for i := range dirs {
		dir := directoryID(t, byte(171+i))
		dirs[i] = dir
		pagesByDir[dir] = multiPageSnapshot(t, instance, dir, byte(181+i), 6).Pages()
	}
	browseDir := directoryID(t, 190)
	pagesByDir[browseDir] = onePageSnapshot(t, instance, browseDir, 191, "index.txt").Pages()

	var currentSpec, peakSpec atomic.Int32
	releaseSpec := make(chan struct{})
	specFull := make(chan struct{})
	var specOnce sync.Once

	client, err := NewClient(ClientConfig{
		ShareInstance:      instance,
		MaxConcurrentLoads: 4,
		Transport: PageTransportFunc(func(ctx context.Context, request ListRequest) ([]byte, error) {
			if request.PageIndex() > 0 {
				n := currentSpec.Add(1)
				for {
					prev := peakSpec.Load()
					if n <= prev || peakSpec.CompareAndSwap(prev, n) {
						break
					}
				}
				if n == 3 {
					specOnce.Do(func() { close(specFull) })
				}
				defer currentSpec.Add(-1)
				select {
				case <-releaseSpec:
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}
			return codec.LoadPagePayload(ctx, pagesByDir[request.DirectoryID()][request.PageIndex()])
		}),
		Verifier: codec,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	// Open 5 (> MaxConcurrentLoads=4) pipelined cursors and pause all 5 after page 0.
	cursors := make([]catalog.DirectoryPageCursor, len(dirs))
	for i, dir := range dirs {
		cursor, openErr := client.OpenDirectoryPages(context.Background(), dir, catalog.PageReadContinuous)
		if openErr != nil {
			t.Fatalf("open cursor %d: %v", i, openErr)
		}
		defer cursor.Close()
		cursors[i] = cursor
		if _, ok, nextErr := cursor.Next(context.Background()); nextErr != nil || !ok {
			t.Fatalf("cursor %d page 0 = (%v, %v)", i, ok, nextErr)
		}
	}
	select {
	case <-specFull:
	case <-time.After(2 * time.Second):
		t.Fatalf("expected speculative pool to reach 3, peak=%d", peakSpec.Load())
	}

	// Idle paused cursors must never bypass speculativePageLimit or pin activeCursorFetches.
	if peakSpec.Load() != 3 {
		t.Fatalf("paused cursors exceeded speculative pool cap: peak=%d, want 3", peakSpec.Load())
	}
	browseCursor, err := client.OpenDirectoryPages(context.Background(), browseDir, catalog.PageReadOnDemand)
	if err != nil {
		t.Fatalf("open browse cursor: %v", err)
	}
	defer browseCursor.Close()
	if got, ok, err := browseCursor.Next(context.Background()); err != nil || !ok || got.PageCount() != 1 {
		t.Fatalf("browse failed with 5 paused pipelined cursors open: ok=%v err=%v", ok, err)
	}
	if snap, err := client.LoadDirectory(context.Background(), browseDir); err != nil || snap.PageCount() != 1 {
		t.Fatalf("LoadDirectory failed with 5 paused pipelined cursors open: err=%v", err)
	}

	close(releaseSpec)
	for i, cursor := range cursors {
		for pageIdx := uint32(1); pageIdx < 6; pageIdx++ {
			if got, ok, err := cursor.Next(context.Background()); err != nil || !ok || got.PageIndex() != pageIdx {
				t.Fatalf("cursor %d page %d = (%d, %v, %v)", i, pageIdx, got.PageIndex(), ok, err)
			}
		}
	}
}

func TestPipelineDoesNotDispatchPastFailedPage(t *testing.T) {
	instance := shareInstance(t, 195)
	directory := directoryID(t, 196)
	pages := multiPageSnapshot(t, instance, directory, 197, 8).Pages()
	codec := newMemoryObjectCodec()

	releasePage1 := make(chan struct{})
	page2Failed := make(chan struct{})
	boom := errors.New("page 2 transport error")

	var mu sync.Mutex
	dispatched := make(map[uint32]int)

	client, err := NewClient(ClientConfig{
		ShareInstance:      instance,
		MaxConcurrentLoads: 4,
		Transport: PageTransportFunc(func(ctx context.Context, request ListRequest) ([]byte, error) {
			idx := request.PageIndex()
			mu.Lock()
			dispatched[idx]++
			mu.Unlock()
			switch idx {
			case 0:
				return codec.LoadPagePayload(ctx, pages[0])
			case 1:
				<-releasePage1
				return codec.LoadPagePayload(ctx, pages[1])
			case 2:
				close(page2Failed)
				return nil, boom
			default:
				<-ctx.Done()
				return nil, ctx.Err()
			}
		}),
		Verifier: codec,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	done := make(chan error, 1)
	go func() {
		_, loadErr := client.LoadDirectory(context.Background(), directory)
		done <- loadErr
	}()

	select {
	case <-page2Failed:
	case <-time.After(2 * time.Second):
		t.Fatal("page 2 did not fail in time")
	}
	close(releasePage1)

	select {
	case err := <-done:
		if !errors.Is(err, boom) {
			t.Fatalf("LoadDirectory error = %v, want %v", err, boom)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("LoadDirectory did not settle")
	}

	mu.Lock()
	defer mu.Unlock()
	for idx := uint32(4); idx < 8; idx++ {
		if dispatched[idx] != 0 {
			t.Fatalf("dispatched page %d after page 2 had already failed: counts=%v", idx, dispatched)
		}
	}
}

func TestPipelineMaxIndex(t *testing.T) {
	tests := []struct {
		name           string
		mode           catalog.PageReadMode
		pageCount      uint32
		clientMaxPages uint32
		wantIndex      uint32
		wantOK         bool
	}{
		{name: "zero value on-demand disabled", mode: catalog.PageReadMode(0), pageCount: 6, clientMaxPages: 16},
		{name: "explicit on-demand disabled", mode: catalog.PageReadOnDemand, pageCount: 6, clientMaxPages: 16},
		{name: "unknown mode fails closed", mode: catalog.PageReadMode(99), pageCount: 6, clientMaxPages: 16},
		{name: "single page disabled", mode: catalog.PageReadContinuous, pageCount: 1, clientMaxPages: 16},
		{name: "continuous bounded by pageCount", mode: catalog.PageReadContinuous, pageCount: 6, clientMaxPages: 16, wantIndex: 5, wantOK: true},
		{name: "continuous bounded by clientMaxPages", mode: catalog.PageReadContinuous, pageCount: 10, clientMaxPages: 4, wantIndex: 3, wantOK: true},
	}
	for _, tc := range tests {
		got, ok := pipelineMaxIndex(tc.mode, tc.pageCount, tc.clientMaxPages)
		if got != tc.wantIndex || ok != tc.wantOK {
			t.Errorf("%s: pipelineMaxIndex(%d, %d, %d) = (%d, %v), want (%d, %v)", tc.name, tc.mode, tc.pageCount, tc.clientMaxPages, got, ok, tc.wantIndex, tc.wantOK)
		}
	}
}

func TestPageSlotPoolTwoTierAdmissionAndShutdown(t *testing.T) {
	for _, tc := range []struct {
		limit           int
		wantSpeculative int
	}{
		{limit: 1, wantSpeculative: 1},
		{limit: 2, wantSpeculative: 2},
		{limit: 3, wantSpeculative: 2},
		{limit: 4, wantSpeculative: 3},
	} {
		pool := newPageSlotPool(tc.limit)
		if got := pool.speculativeCap(); got != tc.wantSpeculative {
			t.Fatalf("newPageSlotPool(%d).speculativeCap() = %d, want %d", tc.limit, got, tc.wantSpeculative)
		}
	}

	pool := newPageSlotPool(4)
	for i := range 3 {
		if !pool.tryAcquireSpeculative() {
			t.Fatalf("speculative slot %d denied prematurely", i)
		}
	}
	if pool.tryAcquireSpeculative() {
		t.Fatal("4th speculative slot admitted past speculativeCap=3")
	}

	// Bounded pipeline primary admission uses the remaining reserved slot up to
	// limit, then rejects further pipeline primary fetches so callers wait.
	if !pool.tryAcquirePrimary() {
		t.Fatal("4th pipeline primary slot denied below limit=4")
	}
	if pool.tryAcquirePrimary() {
		t.Fatal("5th pipeline primary slot admitted past limit=4")
	}

	// Directory-admitted direct/page-0 fetches stay responsive without blocking
	// behind pipeline workers and keep pipeline admissions paused until active
	// drops back below their thresholds.
	pool.acquireDirect()
	if got := pool.activeCount(); got != 5 {
		t.Fatalf("activeCount after 3 speculative + 1 primary + 1 direct = %d, want 5", got)
	}
	if pool.tryAcquireSpeculative() {
		t.Fatal("speculative slot admitted while activeCount exceeds speculativeCap")
	}
	if pool.tryAcquirePrimary() {
		t.Fatal("primary slot admitted while activeCount exceeds limit")
	}

	wakeBefore := pool.wakeChan()
	pool.release()
	select {
	case <-wakeBefore:
	default:
		t.Fatal("release did not broadcast wake channel")
	}
	if pool.tryAcquireSpeculative() {
		t.Fatal("speculative slot admitted at activeCount=4")
	}
	if pool.tryAcquirePrimary() {
		t.Fatal("primary slot admitted at activeCount=4")
	}

	pool.release()
	pool.release()
	if got := pool.activeCount(); got != 2 {
		t.Fatalf("activeCount after 3 releases = %d, want 2", got)
	}
	// While a primary waiter is queued, speculative lookahead must yield even
	// though activeCount is below speculativeCap.
	pool.beginPrimaryWait()
	if pool.tryAcquireSpeculative() {
		t.Fatal("speculative slot admitted while a primary waiter is queued")
	}
	if !pool.tryAcquirePrimary() {
		t.Fatal("primary slot denied while activeCount=2 < limit=4")
	}
	pool.release()
	wakeAfterPrimary := pool.wakeChan()
	pool.endPrimaryWait()
	select {
	case <-wakeAfterPrimary:
	default:
		t.Fatal("endPrimaryWait did not wake speculative waiters when active < speculativeCap")
	}
	if !pool.tryAcquireSpeculative() {
		t.Fatal("speculative slot not resumed once primary waiters cleared")
	}

	pool.close()
	pool.close()
	if got := pool.activeCount(); got != 0 || pool.primaryWaiterCount() != 0 {
		t.Fatalf("state after close = active:%d primaryWaiters:%d, want 0/0", got, pool.primaryWaiterCount())
	}
	if pool.tryAcquireSpeculative() {
		t.Fatal("closed pool admitted speculative slot")
	}
	if pool.tryAcquirePrimary() {
		t.Fatal("closed pool admitted primary slot")
	}
	pool.acquireDirect()
	if got := pool.activeCount(); got != 0 {
		t.Fatalf("closed pool admitted direct slot: active=%d", got)
	}
	select {
	case <-pool.wakeChan():
	default:
		t.Fatal("closed pool wakeChan must remain closed")
	}
}

func TestTwoPageDirectorySkipsLoadPipelineButKeepsCursorLookahead(t *testing.T) {
	instance := shareInstance(t, 200)
	directory := directoryID(t, 201)
	want := twoPageSnapshot(t, instance, directory, 202, "alpha.txt", "beta.txt")
	pages := want.Pages()
	codec := newMemoryObjectCodec()

	t.Run("LoadDirectory fetches page 1 serially without allocating a pipeline", func(t *testing.T) {
		var client *Client
		var page1Pipelines int
		var page1ActiveSlots int
		var page1Observed atomic.Bool

		var err error
		client, err = NewClient(ClientConfig{
			ShareInstance:      instance,
			MaxConcurrentLoads: 4,
			Transport: PageTransportFunc(func(ctx context.Context, request ListRequest) ([]byte, error) {
				if request.PageIndex() == 1 {
					client.mu.Lock()
					page1Pipelines = len(client.pipelineCancels)
					client.mu.Unlock()
					page1ActiveSlots = client.pageSlots.activeCount()
					page1Observed.Store(true)
				}
				return codec.LoadPagePayload(ctx, pages[request.PageIndex()])
			}),
			Verifier: codec,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer client.Close()

		got, err := client.LoadDirectory(context.Background(), directory)
		if err != nil {
			t.Fatalf("LoadDirectory failed: %v", err)
		}
		if !got.Equal(want) {
			t.Fatalf("loaded snapshot mismatch: got %d pages/%d entries, want %d/%d",
				len(got.Pages()), got.EntryCount(), len(want.Pages()), want.EntryCount())
		}
		if !page1Observed.Load() {
			t.Fatal("page 1 fetch was not observed")
		}
		if page1Pipelines != 0 {
			t.Fatalf("active load pipelines during 2-page fetch = %d, want 0", page1Pipelines)
		}
		if page1ActiveSlots != 1 {
			t.Fatalf("active page slots during 2-page fetch = %d, want 1", page1ActiveSlots)
		}
		client.mu.Lock()
		remainingInflight := client.inflightBytes
		client.mu.Unlock()
		if remainingInflight != 0 || client.pageSlots.activeCount() != 0 {
			t.Fatalf("residual accounting inflightBytes=%d activeSlots=%d",
				remainingInflight, client.pageSlots.activeCount())
		}
	})

	t.Run("OpenDirectoryPages(PageReadContinuous) still pipelines page 1 while caller processes page 0", func(t *testing.T) {
		page1Started := make(chan struct{})
		releasePage1 := make(chan struct{})

		client, err := NewClient(ClientConfig{
			ShareInstance:      instance,
			MaxConcurrentLoads: 4,
			Transport: PageTransportFunc(func(ctx context.Context, request ListRequest) ([]byte, error) {
				if request.PageIndex() == 1 {
					close(page1Started)
					select {
					case <-releasePage1:
					case <-ctx.Done():
						return nil, ctx.Err()
					}
				}
				return codec.LoadPagePayload(ctx, pages[request.PageIndex()])
			}),
			Verifier: codec,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer client.Close()

		cursor, err := client.OpenDirectoryPages(context.Background(), directory, catalog.PageReadContinuous)
		if err != nil {
			t.Fatal(err)
		}
		defer cursor.Close()

		page0, ok, err := cursor.Next(context.Background())
		if err != nil || !ok || page0.PageIndex() != 0 || page0.PageCount() != 2 {
			t.Fatalf("page 0 = (%+v, %v, %v)", page0, ok, err)
		}
		select {
		case <-page1Started:
		case <-time.After(2 * time.Second):
			t.Fatal("2-page cursor did not overlap page 1 fetch with caller processing of page 0")
		}
		close(releasePage1)

		page1, ok, err := cursor.Next(context.Background())
		if err != nil || !ok || page1.PageIndex() != 1 || !page1.Terminal() {
			t.Fatalf("page 1 = (%+v, %v, %v)", page1, ok, err)
		}
		if _, ok, err := cursor.Next(context.Background()); err != nil || ok {
			t.Fatalf("post-terminal Next = (%v, %v)", ok, err)
		}
	})
}

func TestPageCursorCloseIsNonBlockingWhilePipelineDrains(t *testing.T) {
	instance := shareInstance(t, 205)
	wideDir := directoryID(t, 206)
	browseDir := directoryID(t, 207)
	widePages := multiPageSnapshot(t, instance, wideDir, 208, 6).Pages()
	browsePages := onePageSnapshot(t, instance, browseDir, 209, "readme.txt").Pages()
	codec := newMemoryObjectCodec()

	waveStarted := make(chan struct{})
	waveCancelled := make(chan struct{})
	releaseWorkers := make(chan struct{})
	var startedCount, cancelledCount atomic.Int32
	var startedOnce, cancelledOnce, releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseWorkers) }) }

	client, err := NewClient(ClientConfig{
		ShareInstance:      instance,
		MaxConcurrentLoads: 4,
		Transport: PageTransportFunc(func(ctx context.Context, request ListRequest) ([]byte, error) {
			if request.DirectoryID() == browseDir {
				return codec.LoadPagePayload(ctx, browsePages[0])
			}
			idx := request.PageIndex()
			if idx >= 1 && idx <= 3 {
				if startedCount.Add(1) == 3 {
					startedOnce.Do(func() { close(waveStarted) })
				}
				<-ctx.Done()
				if cancelledCount.Add(1) == 3 {
					cancelledOnce.Do(func() { close(waveCancelled) })
				}
				<-releaseWorkers
				return nil, ctx.Err()
			}
			return codec.LoadPagePayload(ctx, widePages[idx])
		}),
		Verifier: codec,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		release()
		client.Close()
	}()

	wideCursor, err := client.OpenDirectoryPages(context.Background(), wideDir, catalog.PageReadContinuous)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, err := wideCursor.Next(context.Background()); err != nil || !ok {
		t.Fatalf("wide page 0 = (%v, %v)", ok, err)
	}
	select {
	case <-waveStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("speculative workers did not start")
	}

	// Close must signal cancellation and return immediately without blocking on
	// draining transport workers.
	closeDone := make(chan error, 1)
	go func() { closeDone <- wideCursor.Close() }()
	select {
	case closeErr := <-closeDone:
		if closeErr != nil {
			t.Fatalf("wideCursor.Close() = %v", closeErr)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("wideCursor.Close() blocked waiting for draining pipeline workers")
	}
	select {
	case <-waveCancelled:
	case <-time.After(2 * time.Second):
		t.Fatalf("cancelled speculative workers = %d, want 3", cancelledCount.Load())
	}

	// While the closed cursor's 3 speculative workers are still unwinding, a new
	// primary Page 0 fetch must proceed immediately without ErrClientBudget.
	browseCursor, err := client.OpenDirectoryPages(context.Background(), browseDir, catalog.PageReadOnDemand)
	if err != nil {
		t.Fatal(err)
	}
	if got, ok, err := browseCursor.Next(context.Background()); err != nil || !ok || got.PageCount() != 1 {
		_ = browseCursor.Close()
		t.Fatalf("primary fetch while closed pipeline drains = (%v, %v)", ok, err)
	}
	if err := browseCursor.Close(); err != nil {
		t.Fatalf("browseCursor.Close() = %v", err)
	}

	release()
	client.Close()
	if active := client.pageSlots.activeCount(); active != 0 {
		t.Fatalf("residual activeSlots after Client.Close() = %d, want 0", active)
	}
}

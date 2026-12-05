package catalogflow

import (
	"context"
	"errors"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/windshare/windshare/core/catalog"
)

func waitForCondition(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", desc)
		}
		runtime.Gosched()
		time.Sleep(time.Millisecond)
	}
}

func recordAtomicPeak(peak *atomic.Int32, current int32) {
	for {
		prev := peak.Load()
		if current <= prev || peak.CompareAndSwap(prev, current) {
			return
		}
	}
}

func TestConcurrentContinuousCursorsStayBoundedWithoutBudgetFailure(t *testing.T) {
	const (
		maxConcurrent = 4
		cursorCount   = 8
		pageCount     = 6
	)
	instance := shareInstance(t, 210)
	codec := newMemoryObjectCodec()
	pagesByDir := make(map[catalog.DirectoryID][]catalog.CatalogPage, cursorCount)
	dirs := make([]catalog.DirectoryID, cursorCount)
	for i := range cursorCount {
		dir := directoryID(t, byte(211+i))
		dirs[i] = dir
		pagesByDir[dir] = multiPageSnapshot(t, instance, dir, byte(221+i), pageCount).Pages()
	}

	var currentPageInflight, peakPageInflight atomic.Int32
	var gatedCount atomic.Int32
	waveFull := make(chan struct{})
	releaseWave := make(chan struct{})
	var waveOnce sync.Once

	client, err := NewClient(ClientConfig{
		ShareInstance:      instance,
		MaxConcurrentLoads: maxConcurrent,
		Transport: PageTransportFunc(func(ctx context.Context, request ListRequest) ([]byte, error) {
			idx := request.PageIndex()
			if idx > 0 {
				n := currentPageInflight.Add(1)
				recordAtomicPeak(&peakPageInflight, n)
				defer currentPageInflight.Add(-1)
				if gatedCount.Add(1) <= maxConcurrent {
					if n == maxConcurrent {
						waveOnce.Do(func() { close(waveFull) })
					}
					select {
					case <-releaseWave:
					case <-ctx.Done():
						return nil, ctx.Err()
					}
				}
			}
			return codec.LoadPagePayload(ctx, pagesByDir[request.DirectoryID()][idx])
		}),
		Verifier: codec,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	// Stagger page 0 reads so every cursor transitions into its pagePipeline.
	cursors := make([]catalog.DirectoryPageCursor, cursorCount)
	for i, dir := range dirs {
		cursor, openErr := client.OpenDirectoryPages(context.Background(), dir, catalog.PageReadContinuous)
		if openErr != nil {
			t.Fatalf("open cursor %d: %v", i, openErr)
		}
		defer cursor.Close()
		cursors[i] = cursor
		if got, ok, nextErr := cursor.Next(context.Background()); nextErr != nil || !ok || got.PageIndex() != 0 {
			t.Fatalf("cursor %d page 0 = (%d, %v, %v)", i, got.PageIndex(), ok, nextErr)
		}
	}

	errCh := make(chan error, cursorCount)
	var wg sync.WaitGroup
	for i, cursor := range cursors {
		wg.Add(1)
		go func(id int, c catalog.DirectoryPageCursor) {
			defer wg.Done()
			for want := uint32(1); want < pageCount; want++ {
				got, ok, nextErr := c.Next(context.Background())
				if nextErr != nil || !ok || got.PageIndex() != want {
					errCh <- nextErr
					return
				}
			}
			if _, ok, nextErr := c.Next(context.Background()); nextErr != nil || ok {
				errCh <- nextErr
			}
		}(i, cursor)
	}

	select {
	case <-waveFull:
	case <-time.After(2 * time.Second):
		t.Fatalf("did not reach %d concurrent pipeline fetches, peak=%d", maxConcurrent, peakPageInflight.Load())
	}
	// Four cursors hold the 4 active pipeline slots (or wait on their own in-flight
	// workers); at least 4 remaining cursors must wait cleanly as primary waiters.
	waitForCondition(t, 2*time.Second, "concurrent continuous cursors to queue as primary waiters", func() bool {
		return client.pageSlots.primaryWaiterCount() >= cursorCount-maxConcurrent
	})
	if peak := peakPageInflight.Load(); peak != maxConcurrent {
		t.Fatalf("peak concurrent pipeline fetches while gated = %d, want %d", peak, maxConcurrent)
	}

	close(releaseWave)
	wg.Wait()
	close(errCh)
	for drainErr := range errCh {
		t.Fatalf("concurrent continuous cursor failed: %v", drainErr)
	}
	if peak := peakPageInflight.Load(); peak != maxConcurrent {
		t.Fatalf("overall peak concurrent pipeline fetches = %d, want %d", peak, maxConcurrent)
	}
	if active, waiters := client.pageSlots.activeCount(), client.pageSlots.primaryWaiterCount(); active != 0 || waiters != 0 {
		t.Fatalf("residual pool state active=%d primaryWaiters=%d, want 0/0", active, waiters)
	}
}

func TestPrimaryPipelineWaitersNotStarvedAtMaxConcurrentTwo(t *testing.T) {
	instance := shareInstance(t, 230)
	dirA := directoryID(t, 231)
	dirB := directoryID(t, 232)
	codec := newMemoryObjectCodec()
	pagesByDir := map[catalog.DirectoryID][]catalog.CatalogPage{
		dirA: multiPageSnapshot(t, instance, dirA, 233, 6).Pages(),
		dirB: multiPageSnapshot(t, instance, dirB, 234, 3).Pages(),
	}

	var currentPipelineInflight, peakPipelineInflight atomic.Int32
	var dirAStarted atomic.Int32
	var dirAPage3Dispatched atomic.Bool
	dirASaturated := make(chan struct{})
	releaseA1 := make(chan struct{})
	releaseA2 := make(chan struct{})
	dirBPage1Started := make(chan struct{})
	releaseB1 := make(chan struct{})
	var satOnce, b1Once sync.Once

	client, err := NewClient(ClientConfig{
		ShareInstance:      instance,
		MaxConcurrentLoads: 2,
		Transport: PageTransportFunc(func(ctx context.Context, request ListRequest) ([]byte, error) {
			idx := request.PageIndex()
			if idx > 0 {
				n := currentPipelineInflight.Add(1)
				recordAtomicPeak(&peakPipelineInflight, n)
				defer currentPipelineInflight.Add(-1)
			}
			switch request.DirectoryID() {
			case dirA:
				switch idx {
				case 1:
					if dirAStarted.Add(1) == 2 {
						satOnce.Do(func() { close(dirASaturated) })
					}
					select {
					case <-releaseA1:
					case <-ctx.Done():
						return nil, ctx.Err()
					}
				case 2:
					if dirAStarted.Add(1) == 2 {
						satOnce.Do(func() { close(dirASaturated) })
					}
					select {
					case <-releaseA2:
					case <-ctx.Done():
						return nil, ctx.Err()
					}
				case 3:
					dirAPage3Dispatched.Store(true)
				}
			case dirB:
				if idx == 1 {
					b1Once.Do(func() { close(dirBPage1Started) })
					select {
					case <-releaseB1:
					case <-ctx.Done():
						return nil, ctx.Err()
					}
				}
			}
			return codec.LoadPagePayload(ctx, pagesByDir[request.DirectoryID()][idx])
		}),
		Verifier: codec,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	cursorA, err := client.OpenDirectoryPages(context.Background(), dirA, catalog.PageReadContinuous)
	if err != nil {
		t.Fatal(err)
	}
	defer cursorA.Close()
	if _, ok, err := cursorA.Next(context.Background()); err != nil || !ok {
		t.Fatalf("dirA page 0 = (%v, %v)", ok, err)
	}
	select {
	case <-dirASaturated:
	case <-time.After(2 * time.Second):
		t.Fatal("dirA did not saturate both pipeline slots")
	}

	cursorB, err := client.OpenDirectoryPages(context.Background(), dirB, catalog.PageReadContinuous)
	if err != nil {
		t.Fatal(err)
	}
	defer cursorB.Close()
	if _, ok, err := cursorB.Next(context.Background()); err != nil || !ok {
		t.Fatalf("dirB page 0 = (%v, %v)", ok, err)
	}

	bPage1Done := make(chan error, 1)
	go func() {
		got, ok, nextErr := cursorB.Next(context.Background())
		if nextErr != nil {
			bPage1Done <- nextErr
			return
		}
		if !ok || got.PageIndex() != 1 {
			bPage1Done <- errors.New("unexpected dirB page 1 result")
			return
		}
		bPage1Done <- nil
	}()
	waitForCondition(t, 2*time.Second, "dirB to register as primary waiter", func() bool {
		return client.pageSlots.primaryWaiterCount() == 1
	})

	// Free one slot from dirA and immediately trigger dirA's opportunistic refill.
	// Speculative lookahead must yield while dirB is waiting so dirB gets slot 2.
	close(releaseA1)
	if got, ok, err := cursorA.Next(context.Background()); err != nil || !ok || got.PageIndex() != 1 {
		t.Fatalf("dirA page 1 = (%d, %v, %v)", got.PageIndex(), ok, err)
	}
	select {
	case <-dirBPage1Started:
	case <-time.After(2 * time.Second):
		t.Fatal("dirB page 1 was starved by dirA speculative refill at MaxConcurrentLoads=2")
	}
	if dirAPage3Dispatched.Load() {
		t.Fatal("dirA speculative page 3 stole slot from waiting primary dirB")
	}
	close(releaseB1)
	if err := <-bPage1Done; err != nil {
		t.Fatalf("dirB page 1 failed: %v", err)
	}
	close(releaseA2)

	if got, ok, err := cursorB.Next(context.Background()); err != nil || !ok || got.PageIndex() != 2 {
		t.Fatalf("dirB page 2 = (%d, %v, %v)", got.PageIndex(), ok, err)
	}
	for want := uint32(2); want < 6; want++ {
		if got, ok, err := cursorA.Next(context.Background()); err != nil || !ok || got.PageIndex() != want {
			t.Fatalf("dirA page %d = (%d, %v, %v)", want, got.PageIndex(), ok, err)
		}
	}
	if peak := peakPipelineInflight.Load(); peak > 2 {
		t.Fatalf("peak pipeline inflight at MaxConcurrentLoads=2 = %d, want <= 2", peak)
	}
	if active, waiters := client.pageSlots.activeCount(), client.pageSlots.primaryWaiterCount(); active != 0 || waiters != 0 {
		t.Fatalf("residual pool state active=%d primaryWaiters=%d, want 0/0", active, waiters)
	}
}

func TestStalledContinuousCursorCloseBoundsStrandedPipelineWorkers(t *testing.T) {
	const (
		maxConcurrent = 4
		iterations    = 10
	)
	instance := shareInstance(t, 240)
	wideDir := directoryID(t, 241)
	browseDir := directoryID(t, 242)
	widePages := multiPageSnapshot(t, instance, wideDir, 243, 6).Pages()
	browsePages := onePageSnapshot(t, instance, browseDir, 244, "index.txt").Pages()
	codec := newMemoryObjectCodec()

	var launchedPageWorkers atomic.Int32
	threeStarted := make(chan struct{})
	fourthStarted := make(chan struct{})
	releaseWorkers := make(chan struct{})
	var threeOnce, fourthOnce, releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseWorkers) }) }

	client, err := NewClient(ClientConfig{
		ShareInstance:      instance,
		MaxConcurrentLoads: maxConcurrent,
		Transport: PageTransportFunc(func(ctx context.Context, request ListRequest) ([]byte, error) {
			if request.DirectoryID() == browseDir {
				return codec.LoadPagePayload(ctx, browsePages[0])
			}
			if request.PageIndex() == 0 {
				return codec.LoadPagePayload(ctx, widePages[0])
			}
			n := launchedPageWorkers.Add(1)
			if n == 3 {
				threeOnce.Do(func() { close(threeStarted) })
			}
			if n == 4 {
				fourthOnce.Do(func() { close(fourthStarted) })
			}
			// Simulate a stalled transport ignoring ctx cancellation until teardown.
			<-releaseWorkers
			return nil, ctx.Err()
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

	// Iteration 1 saturates the 3 speculative slots after page 0 and closes non-blockingly.
	cursor1, err := client.OpenDirectoryPages(context.Background(), wideDir, catalog.PageReadContinuous)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, err := cursor1.Next(context.Background()); err != nil || !ok {
		t.Fatalf("iter 1 page 0 = (%v, %v)", ok, err)
	}
	select {
	case <-threeStarted:
	case <-time.After(2 * time.Second):
		t.Fatalf("speculative workers started = %d, want 3", launchedPageWorkers.Load())
	}
	if err := cursor1.Close(); err != nil {
		t.Fatalf("cursor1.Close() = %v", err)
	}

	// Iteration 2 consumes the 4th (primary) pipeline slot on Next(page 1), then cancels/closes.
	cursor2, err := client.OpenDirectoryPages(context.Background(), wideDir, catalog.PageReadContinuous)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, err := cursor2.Next(context.Background()); err != nil || !ok {
		t.Fatalf("iter 2 page 0 = (%v, %v)", ok, err)
	}
	ctx2, cancel2 := context.WithCancel(context.Background())
	next2Done := make(chan error, 1)
	go func() {
		_, _, nextErr := cursor2.Next(ctx2)
		next2Done <- nextErr
	}()
	select {
	case <-fourthStarted:
	case <-time.After(2 * time.Second):
		t.Fatalf("4th pipeline worker did not start, total=%d", launchedPageWorkers.Load())
	}
	cancel2()
	if err := <-next2Done; !errors.Is(err, context.Canceled) {
		t.Fatalf("cursor2.Next(page 1) after cancel = %v, want context.Canceled", err)
	}
	if err := cursor2.Close(); err != nil {
		t.Fatalf("cursor2.Close() = %v", err)
	}

	// Iterations 3..10 must not spawn any additional pipeline workers beyond MaxConcurrentLoads.
	for iter := 3; iter <= iterations; iter++ {
		cursor, openErr := client.OpenDirectoryPages(context.Background(), wideDir, catalog.PageReadContinuous)
		if openErr != nil {
			t.Fatalf("iter %d open: %v", iter, openErr)
		}
		if _, ok, nextErr := cursor.Next(context.Background()); nextErr != nil || !ok {
			t.Fatalf("iter %d page 0 = (%v, %v)", iter, ok, nextErr)
		}
		iterCtx, iterCancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() {
			_, _, nextErr := cursor.Next(iterCtx)
			done <- nextErr
		}()
		waitForCondition(t, 2*time.Second, "stalled iteration to wait for primary slot", func() bool {
			return client.pageSlots.primaryWaiterCount() == 1
		})
		iterCancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Fatalf("iter %d Next(page 1) = %v, want context.Canceled", iter, err)
		}
		if err := cursor.Close(); err != nil {
			t.Fatalf("iter %d Close() = %v", iter, err)
		}
	}

	if got := launchedPageWorkers.Load(); got != maxConcurrent {
		t.Fatalf("stranded pipeline workers across %d stalled iterations = %d, want %d", iterations, got, maxConcurrent)
	}
	if waiters := client.pageSlots.primaryWaiterCount(); waiters != 0 {
		t.Fatalf("residual primaryWaiters = %d, want 0", waiters)
	}

	// Even with 4 pipeline workers stranded, an interactive page-0 browse must
	// still succeed immediately without blocking on stalled pipeline drains.
	browseCursor, err := client.OpenDirectoryPages(context.Background(), browseDir, catalog.PageReadOnDemand)
	if err != nil {
		t.Fatal(err)
	}
	if got, ok, err := browseCursor.Next(context.Background()); err != nil || !ok || got.PageCount() != 1 {
		_ = browseCursor.Close()
		t.Fatalf("interactive browse while 4 pipeline workers stalled = (%v, %v)", ok, err)
	}
	if err := browseCursor.Close(); err != nil {
		t.Fatalf("browseCursor.Close() = %v", err)
	}

	release()
	client.Close()
	if active, waiters := client.pageSlots.activeCount(), client.pageSlots.primaryWaiterCount(); active != 0 || waiters != 0 {
		t.Fatalf("residual pool state after Client.Close() active=%d primaryWaiters=%d, want 0/0", active, waiters)
	}
}

func TestCancelledPrimaryWaiterResumesSpeculativeLookahead(t *testing.T) {
	instance := shareInstance(t, 245)
	dirA := directoryID(t, 246)
	dirB := directoryID(t, 247)
	dirC := directoryID(t, 248)
	codec := newMemoryObjectCodec()
	pagesByDir := map[catalog.DirectoryID][]catalog.CatalogPage{
		dirA: multiPageSnapshot(t, instance, dirA, 249, 6).Pages(),
		dirB: multiPageSnapshot(t, instance, dirB, 250, 3).Pages(),
		dirC: multiPageSnapshot(t, instance, dirC, 251, 3).Pages(),
	}

	var dirASpecStarted atomic.Int32
	dirASaturated := make(chan struct{})
	dirBPage1Started := make(chan struct{})
	dirAPage4Started := make(chan struct{})
	releaseA12 := make(chan struct{})
	releaseRest := make(chan struct{})
	var satOnce, b1Once, a4Once sync.Once

	client, err := NewClient(ClientConfig{
		ShareInstance:      instance,
		MaxConcurrentLoads: 4,
		Transport: PageTransportFunc(func(ctx context.Context, request ListRequest) ([]byte, error) {
			idx := request.PageIndex()
			if idx > 0 {
				switch request.DirectoryID() {
				case dirA:
					switch idx {
					case 1, 2:
						if dirASpecStarted.Add(1) == 3 {
							satOnce.Do(func() { close(dirASaturated) })
						}
						select {
						case <-releaseA12:
						case <-ctx.Done():
							return nil, ctx.Err()
						}
					case 3:
						if dirASpecStarted.Add(1) == 3 {
							satOnce.Do(func() { close(dirASaturated) })
						}
						select {
						case <-releaseRest:
						case <-ctx.Done():
							return nil, ctx.Err()
						}
					case 4:
						a4Once.Do(func() { close(dirAPage4Started) })
					}
				case dirB:
					if idx == 1 {
						b1Once.Do(func() { close(dirBPage1Started) })
						select {
						case <-releaseRest:
						case <-ctx.Done():
							return nil, ctx.Err()
						}
					}
				}
			}
			return codec.LoadPagePayload(ctx, pagesByDir[request.DirectoryID()][idx])
		}),
		Verifier: codec,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	cursorA, _ := client.OpenDirectoryPages(context.Background(), dirA, catalog.PageReadContinuous)
	defer cursorA.Close()
	if _, ok, err := cursorA.Next(context.Background()); err != nil || !ok {
		t.Fatalf("dirA page 0 = (%v, %v)", ok, err)
	}
	<-dirASaturated

	cursorB, _ := client.OpenDirectoryPages(context.Background(), dirB, catalog.PageReadContinuous)
	defer cursorB.Close()
	if _, ok, err := cursorB.Next(context.Background()); err != nil || !ok {
		t.Fatalf("dirB page 0 = (%v, %v)", ok, err)
	}
	bDone := make(chan error, 1)
	go func() {
		_, ok, nextErr := cursorB.Next(context.Background())
		if nextErr != nil {
			bDone <- nextErr
			return
		}
		if !ok {
			bDone <- errors.New("dirB page 1 unexpectedly terminated")
			return
		}
		bDone <- nil
	}()
	<-dirBPage1Started

	// All 4 slots are now occupied (dirA pages 1..3 + dirB page 1). dirC must
	// wait as primary; cancelling dirC must clear primaryWaiters so dirA's
	// speculative lookahead resumes cleanly once slots drop below 3.
	cursorC, _ := client.OpenDirectoryPages(context.Background(), dirC, catalog.PageReadContinuous)
	defer cursorC.Close()
	if _, ok, err := cursorC.Next(context.Background()); err != nil || !ok {
		t.Fatalf("dirC page 0 = (%v, %v)", ok, err)
	}
	ctxC, cancelC := context.WithCancel(context.Background())
	cDone := make(chan error, 1)
	go func() {
		_, _, nextErr := cursorC.Next(ctxC)
		cDone <- nextErr
	}()
	waitForCondition(t, 2*time.Second, "dirC to wait as primary", func() bool {
		return client.pageSlots.primaryWaiterCount() == 1
	})
	cancelC()
	if err := <-cDone; !errors.Is(err, context.Canceled) {
		t.Fatalf("dirC cancelled Next = %v, want context.Canceled", err)
	}
	if waiters := client.pageSlots.primaryWaiterCount(); waiters != 0 {
		t.Fatalf("primaryWaiters after cancel = %d, want 0", waiters)
	}

	close(releaseA12)
	// Wait until both released workers drop active slots below speculativeLimit=3
	// before popping page 1 so the refill check observes the freed capacity.
	waitForCondition(t, 2*time.Second, "dirA pages 1 and 2 to release slots", func() bool {
		return client.pageSlots.activeCount() == 2
	})
	if got, ok, err := cursorA.Next(context.Background()); err != nil || !ok || got.PageIndex() != 1 {
		t.Fatalf("dirA page 1 = (%d, %v, %v)", got.PageIndex(), ok, err)
	}
	select {
	case <-dirAPage4Started:
	case <-time.After(2 * time.Second):
		t.Fatal("speculative lookahead did not resume after primary waiter cancelled")
	}

	close(releaseRest)
	if err := <-bDone; err != nil {
		t.Fatalf("dirB page 1 failed: %v", err)
	}
	for want := uint32(2); want < 6; want++ {
		if got, ok, err := cursorA.Next(context.Background()); err != nil || !ok || got.PageIndex() != want {
			t.Fatalf("dirA page %d = (%d, %v, %v)", want, got.PageIndex(), ok, err)
		}
	}
	if active, waiters := client.pageSlots.activeCount(), client.pageSlots.primaryWaiterCount(); active != 0 || waiters != 0 {
		t.Fatalf("residual pool state active=%d primaryWaiters=%d, want 0/0", active, waiters)
	}
}

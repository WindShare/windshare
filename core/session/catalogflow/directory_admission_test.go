package catalogflow

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"

	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/diagnostics"
)

func TestDirectoryAdmissionSharesSlotsAcrossDownloadsAndBrowse(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const limit = MaxConcurrentDirectoryLoads
		instance := shareInstance(t, 1)
		directory := directoryID(t, 2)
		page := onePageSnapshot(t, instance, directory, 3, "file").Pages()[0]
		codec := newMemoryObjectCodec()
		object, err := codec.LoadPagePayload(t.Context(), page)
		if err != nil {
			t.Fatal(err)
		}
		started := make(chan struct{}, limit+2)
		release := make(chan struct{}, limit+2)
		client, err := NewClient(ClientConfig{
			ShareInstance: instance, Verifier: codec,
			Transport: PageTransportFunc(func(ctx context.Context, _ ListRequest) ([]byte, error) {
				started <- struct{}{}
				select {
				case <-release:
					return object, nil
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}),
		})
		if err != nil {
			t.Fatal(err)
		}
		defer client.Close()
		read := func(mode catalog.PageReadMode) <-chan error {
			cursor, err := client.OpenDirectoryPages(t.Context(), directory, mode)
			if err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() {
				defer cursor.Close()
				got, ok, err := cursor.Next(t.Context())
				if err == nil && (!ok || got.Commitment() != page.Commitment()) {
					err = errors.New("missing or incorrect page")
				}
				done <- err
			}()
			return done
		}
		requests := make([]<-chan error, 0, limit+2)
		for range limit {
			requests = append(requests, read(catalog.PageReadContinuous))
			<-started
		}
		requests = append(requests, read(catalog.PageReadContinuous), read(catalog.PageReadOnDemand))
		synctest.Wait()
		if len(started) != 0 {
			t.Fatal("queued requests reached the transport")
		}
		for _, done := range requests {
			select {
			case err := <-done:
				t.Fatalf("read finished while all slots occupied: %v", err)
			default:
			}
		}
		for range 2 {
			release <- struct{}{}
			<-started
		}
		for range limit {
			release <- struct{}{}
		}
		for _, done := range requests {
			if err := <-done; err != nil {
				t.Fatal(err)
			}
		}
	})
}

func TestDirectoryAdmissionCoalescesQueuedLoadsAndPreservesOrder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		instance := shareInstance(t, 10)
		active, shared, abandoned, browse := directoryID(t, 11), directoryID(t, 12), directoryID(t, 13), directoryID(t, 14)
		want := onePageSnapshot(t, instance, shared, 15, "file")
		codec := newMemoryObjectCodec()
		object, err := codec.LoadPagePayload(t.Context(), want.Pages()[0])
		if err != nil {
			t.Fatal(err)
		}
		started := make(chan catalog.DirectoryID, 4)
		release := make(chan struct{})
		client, err := NewClient(ClientConfig{
			ShareInstance: instance, MaxConcurrentLoads: 1, Verifier: codec,
			Transport: PageTransportFunc(func(ctx context.Context, req ListRequest) ([]byte, error) {
				started <- req.DirectoryID()
				if req.DirectoryID() == shared {
					select {
					case <-release:
						return object, nil
					case <-ctx.Done():
						return nil, ctx.Err()
					}
				}
				<-ctx.Done()
				return nil, ctx.Err()
			}),
		})
		if err != nil {
			t.Fatal(err)
		}
		defer client.Close()
		open := func(dir catalog.DirectoryID) (catalog.DirectoryPageCursor, <-chan error) {
			cur, err := client.OpenDirectoryPages(t.Context(), dir, catalog.PageReadOnDemand)
			if err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() { _, _, err := cur.Next(t.Context()); done <- err }()
			synctest.Wait()
			return cur, done
		}
		first, firstDone := open(active)
		if <-started != active {
			t.Fatal("wrong first request")
		}
		acquire := func(dir catalog.DirectoryID) (context.CancelFunc, <-chan error) {
			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan error, 1)
			go func() {
				got, release, err := client.AcquireDirectory(ctx, dir)
				release()
				if err == nil && !got.Equal(want) {
					err = errors.New("wrong snapshot")
				}
				done <- err
			}()
			synctest.Wait()
			return cancel, done
		}
		abandon, abandonedDone := acquire(abandoned)
		abandon()
		if err := <-abandonedDone; !errors.Is(err, context.Canceled) || client.CachedBytes() != 0 {
			t.Fatalf("abandoned request: err=%v bytes=%d", err, client.CachedBytes())
		}
		cancel, sharedDone := acquire(shared)
		defer cancel()
		closed, closedDone := open(abandoned)
		_ = closed.Close()
		if err := <-closedDone; !errors.Is(err, context.Canceled) {
			t.Fatalf("queued cursor closed: %v", err)
		}
		last, lastDone := open(browse)
		loaded := make(chan error, 1)
		go func() {
			got, err := client.LoadDirectory(t.Context(), shared)
			if err == nil && !got.Equal(want) {
				err = errors.New("wrong shared result")
			}
			loaded <- err
		}()
		assertWaiterCount(t, client, shared, 2)
		_ = first.Close()
		if err := <-firstDone; !errors.Is(err, context.Canceled) {
			t.Fatalf("first cursor close: %v", err)
		}
		if next := <-started; next != shared {
			t.Fatalf("first surviving waiter = %v", next)
		}
		close(release)
		if next := <-started; next != browse {
			t.Fatalf("second surviving waiter = %v", next)
		}
		if err := <-sharedDone; err != nil {
			t.Fatal(err)
		}
		if err := <-loaded; err != nil {
			t.Fatal(err)
		}
		if got, err := client.LoadDirectory(t.Context(), shared); err != nil || !got.Equal(want) {
			t.Fatalf("cached request blocked behind browse: %v", err)
		}
		_ = last.Close()
		if err := <-lastDone; !errors.Is(err, context.Canceled) {
			t.Fatalf("last cursor close: %v", err)
		}
		if !client.ReleaseDirectory(shared) || client.CachedBytes() != 0 {
			t.Fatal("shared load leaked cache or claim")
		}
	})
}

func TestDirectoryAdmissionStopWakesQueuedSnapshotBeforeTransportDrains(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		started := make(chan catalog.DirectoryID, 2)
		client, err := NewClient(ClientConfig{
			ShareInstance: shareInstance(t, 21), MaxConcurrentLoads: 1, Verifier: &countingVerifier{},
			Transport: PageTransportFunc(func(ctx context.Context, req ListRequest) ([]byte, error) {
				started <- req.DirectoryID()
				<-release
				return nil, ctx.Err()
			}),
		})
		if err != nil {
			t.Fatal(err)
		}
		first, second := directoryID(t, 22), directoryID(t, 23)
		running, queued := make(chan error, 1), make(chan error, 1)
		go func() { _, err := client.LoadDirectory(t.Context(), first); running <- err }()
		<-started
		go func() {
			_, release, err := client.AcquireDirectory(t.Context(), second)
			release()
			queued <- err
		}()
		assertWaiterCount(t, client, second, 1)
		client.Stop()
		if err := <-queued; !errors.Is(err, ErrClientClosed) || client.CachedBytes() != 0 {
			t.Fatalf("stopped load: err=%v bytes=%d", err, client.CachedBytes())
		}
		close(release)
		client.Close()
		if err := <-running; !errors.Is(err, ErrClientClosed) || len(started) != 0 {
			t.Fatalf("stopped client: err=%v late requests=%d", err, len(started))
		}
	})
}

func TestDirectoryAdmissionCancellationDuringHandoffReturnsSlot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := &Client{directories: directoryAdmission{limit: 1, active: 1}}
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() {
			client.mu.Lock()
			defer client.mu.Unlock()
			done <- client.acquireCursorSlotLocked(ctx)
		}()
		synctest.Wait()
		// Holding the lock forces cancellation after the grant but before the
		// waiter is able to start a transport.
		client.mu.Lock()
		client.directories.release()
		cancel()
		client.mu.Unlock()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Fatalf("grant race: %v", err)
		}
		if client.directories.active != 0 {
			t.Fatal("canceled handoff leaked a slot")
		}
	})
}

func TestDirectoryAdmissionBoundsBacklogAndTracesPressure(t *testing.T) {
	stream, err := diagnostics.NewStream(4, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	a := directoryAdmission{limit: 1, active: 1, diagnostics: stream.Sink()}
	for range maxPendingDirectoryRequests {
		a.enqueue(func() {})
	}
	if granted, err := a.tryAcquire(); granted || !errors.Is(err, ErrDirectoryQueueFull) {
		t.Fatalf("overflow: granted=%v err=%v", granted, err)
	}
	for range maxPendingDirectoryRequests {
		a.release()
	}
	a.release()
	if acquired, err := a.tryAcquire(); !acquired || err != nil {
		t.Fatalf("queue did not recover: %v", err)
	}
	for _, want := range []struct {
		transition string
		pending    uint64
	}{{"waiting", 1}, {"queue_full", maxPendingDirectoryRequests}, {"drained", 0}} {
		select {
		case record := <-stream.Records():
			got := record.Payload()
			if got.Get("transition").Text() != want.transition || got.Get("pending").Uint() != want.pending {
				t.Fatalf("unexpected pressure event %v, want %+v", got, want)
			}
		default:
			t.Fatalf("missing pressure transition %q", want.transition)
		}
	}
	if len(stream.Records()) != 0 {
		t.Fatal("unexpected pressure event on the uncontended path")
	}
}

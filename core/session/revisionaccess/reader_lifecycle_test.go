package revisionaccess

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/windshare/windshare/core/content"
	"github.com/windshare/windshare/core/transfer"
)

func TestInFlightBlockCanObserveDetachedLeaseBeforeRenewalReply(t *testing.T) {
	reader, source, opened := fixture(t)
	source.read = func(ctx context.Context, id content.LeaseID, requested content.Range, sink transfer.RangeSink) error {
		if id[0] == 1 {
			return content.ErrInvalidLease
		}
		return sink.WriteRange(ctx, requested.Offset, content.BorrowPlaintext(make([]byte, requested.End-requested.Offset)))
	}
	if err := reader.ReadRange(context.Background(), opened.Handle, opened.Descriptor, content.Range{End: 6}, transfer.RangeSinkFunc(func(context.Context, uint64, content.Plaintext) error { return nil })); err != nil {
		t.Fatal(err)
	}
	if source.opens != 2 {
		t.Fatal(source.opens)
	}
}

func TestLateOrMalformedOpenCannotLeakWireLease(t *testing.T) {
	for _, cause := range []string{"descriptor", "file", "zero lease", "caller canceled", "owner closed"} {
		t.Run(cause, func(t *testing.T) {
			reader, source, opened := fixture(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			source.open = func(context.Context, int) (Lease, error) {
				lease := Lease{LeaseID: identity[content.LeaseID](2), Descriptor: opened.Descriptor}
				switch cause {
				case "descriptor":
					lease.Descriptor = content.FileRevisionDescriptor{}
				case "file":
					d := opened.Descriptor
					file := d.FileID()
					file[0]++
					lease.Descriptor, _ = content.NewFileRevisionDescriptor(d.ShareInstance(), file, d.FileRevision(), d.Geometry(), d.ModifiedTime())
				case "zero lease":
					lease.LeaseID = content.LeaseID{}
				case "caller canceled":
					cancel()
				case "owner closed":
					reader.Stop()
				}
				return lease, nil
			}
			if _, err := reader.OpenRevision(ctx, opened.Descriptor.FileID(), OpenDownload); err == nil {
				t.Fatal("invalid open accepted")
			}
			if cause != "zero lease" && (len(source.released) != 1 || source.released[0][0] != 2) {
				t.Fatal(source.released)
			}
		})
	}
}

func TestReplacementCleanupDeadlineIsReportedWhenTheHandleIsReleased(t *testing.T) {
	reader, source, opened := fixture(t)
	source.release = func(id content.LeaseID) error {
		if id[0] == 1 {
			return context.DeadlineExceeded
		}
		return nil
	}
	source.read = func(ctx context.Context, id content.LeaseID, requested content.Range, sink transfer.RangeSink) error {
		if id[0] == 1 {
			return content.ErrLeaseExpired
		}
		return sink.WriteRange(ctx, requested.Offset, content.BorrowPlaintext(make([]byte, requested.Length())))
	}
	sink := transfer.RangeSinkFunc(func(context.Context, uint64, content.Plaintext) error { return nil })
	if err := reader.ReadRange(t.Context(), opened.Handle, opened.Descriptor, content.Range{End: 6}, sink); err != nil {
		t.Fatal(err)
	}
	if err := reader.ReleaseRevision(t.Context(), opened.Handle); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	if len(source.released) != 2 || source.released[1][0] != 2 {
		t.Fatal(source.released)
	}
}

func TestCallerCancellationDuringReplacementCleanupWins(t *testing.T) {
	reader, source, opened := fixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	source.read = func(context.Context, content.LeaseID, content.Range, transfer.RangeSink) error {
		return content.ErrLeaseExpired
	}
	source.release = func(id content.LeaseID) error {
		if id[0] == 1 {
			cancel()
			return context.DeadlineExceeded
		}
		return nil
	}
	sink := transfer.RangeSinkFunc(func(context.Context, uint64, content.Plaintext) error { return nil })
	if err := reader.ReadRange(ctx, opened.Handle, opened.Descriptor, content.Range{End: 6}, sink); err != context.Canceled {
		t.Fatalf("read ended with %v", err)
	}
	if err := reader.ReleaseRevision(t.Context(), opened.Handle); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("release diagnostic = %v", err)
	}
}

func TestMalformedReplacementCannotAliasOriginalLease(t *testing.T) {
	for _, id := range []content.LeaseID{{}, identity[content.LeaseID](1)} {
		reader, source, opened := fixture(t)
		source.open = func(context.Context, int) (Lease, error) {
			return Lease{LeaseID: id, Descriptor: opened.Descriptor}, nil
		}
		source.read = func(context.Context, content.LeaseID, content.Range, transfer.RangeSink) error {
			return content.ErrLeaseExpired
		}
		err := reader.ReadRange(context.Background(), opened.Handle, opened.Descriptor, content.Range{End: 6}, transfer.RangeSinkFunc(func(context.Context, uint64, content.Plaintext) error { return nil }))
		if !errors.Is(err, transfer.ErrRevisionIdentity) || len(source.released) != 0 {
			t.Fatalf("err=%v releases=%v", err, source.released)
		}
	}
}

func TestStopCancelsReadersAndQueuedOperations(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		reader, source, opened := fixture(t)
		entered := make(chan struct{})
		source.read = func(ctx context.Context, _ content.LeaseID, _ content.Range, _ transfer.RangeSink) error {
			close(entered)
			<-ctx.Done()
			return ctx.Err()
		}
		sink := transfer.RangeSinkFunc(func(context.Context, uint64, content.Plaintext) error { return nil })
		results := make(chan error, 2)
		go func() {
			results <- reader.ReadRange(context.Background(), opened.Handle, opened.Descriptor, content.Range{End: 6}, sink)
		}()
		<-entered
		go func() {
			results <- reader.ReadRange(context.Background(), opened.Handle, opened.Descriptor, content.Range{End: 6}, sink)
		}()
		synctest.Wait()
		reader.Stop()
		for range 2 {
			if err := <-results; !errors.Is(err, context.Canceled) {
				t.Fatal(err)
			}
		}
	})
}

func TestBrokenSourceRangesCannotInventProgress(t *testing.T) {
	for _, position := range []struct {
		offset uint64
		data   []byte
	}{{1, []byte{1}}, {0, nil}, {0, make([]byte, 7)}} {
		reader, source, opened := fixture(t)
		source.read = func(ctx context.Context, _ content.LeaseID, _ content.Range, sink transfer.RangeSink) error {
			return sink.WriteRange(ctx, position.offset, content.BorrowPlaintext(position.data))
		}
		err := reader.ReadRange(context.Background(), opened.Handle, opened.Descriptor, content.Range{End: 6}, transfer.RangeSinkFunc(func(context.Context, uint64, content.Plaintext) error {
			t.Fatal("invalid source reached output")
			return nil
		}))
		if !errors.Is(err, transfer.ErrBlockIdentity) {
			t.Fatal(err)
		}
	}
}

func TestReleaseRevisionHonorsCallerCancellationAndShorterDeadline(t *testing.T) {
	t.Run("pre-canceled caller skips remote wait after relinquishing local state", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			reader, source, opened := fixture(t)
			source.releaseCtx = func(ctx context.Context, _ content.LeaseID) error {
				<-ctx.Done()
				return ctx.Err()
			}
			ctx, cancel := context.WithCancel(context.Background())
			cancel()

			started := time.Now()
			err := reader.ReleaseRevision(ctx, opened.Handle)
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("release err = %v, want context.Canceled", err)
			}
			if elapsed := time.Since(started); elapsed >= time.Second {
				t.Fatalf("canceled release stalled for %v", elapsed)
			}
			if len(source.released) != 1 || source.released[0][0] != 1 {
				t.Fatalf("local release handoff skipped: %v", source.released)
			}
			if err := reader.ReleaseRevision(context.Background(), opened.Handle); !errors.Is(err, content.ErrInvalidLease) {
				t.Fatalf("handle remained bound after release: %v", err)
			}
		})
	})

	t.Run("shorter caller deadline is not extended to cleanupTimeout", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			reader, source, opened := fixture(t)
			source.releaseCtx = func(ctx context.Context, _ content.LeaseID) error {
				<-ctx.Done()
				return ctx.Err()
			}
			const shortBudget = 100 * time.Millisecond
			ctx, cancel := context.WithTimeout(context.Background(), shortBudget)
			defer cancel()

			started := time.Now()
			err := reader.ReleaseRevision(ctx, opened.Handle)
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("release err = %v, want context.DeadlineExceeded", err)
			}
			if elapsed := time.Since(started); elapsed >= time.Second {
				t.Fatalf("release extended short deadline to %v", elapsed)
			}
		})
	})

	t.Run("pre-expired caller deadline still relinquishes local state when uncontended", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			reader, source, opened := fixture(t)
			source.releaseCtx = func(ctx context.Context, _ content.LeaseID) error {
				<-ctx.Done()
				return ctx.Err()
			}
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
			defer cancel()
			time.Sleep(20 * time.Millisecond)

			started := time.Now()
			err := reader.ReleaseRevision(ctx, opened.Handle)
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("release err = %v, want context.DeadlineExceeded", err)
			}
			if elapsed := time.Since(started); elapsed >= time.Second {
				t.Fatalf("expired release stalled for %v", elapsed)
			}
			if len(source.released) != 1 || source.released[0][0] != 1 {
				t.Fatalf("local release handoff skipped: %v", source.released)
			}
		})
	})

	t.Run("shorter caller deadline bounds contended acquire", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			reader, source, opened := fixture(t)
			entered, releaseRead := make(chan struct{}), make(chan struct{})
			source.read = func(context.Context, content.LeaseID, content.Range, transfer.RangeSink) error {
				close(entered)
				<-releaseRead
				return context.Canceled
			}
			readDone := make(chan error, 1)
			go func() {
				readDone <- reader.ReadRange(context.Background(), opened.Handle, opened.Descriptor, content.Range{End: 6}, transfer.RangeSinkFunc(func(context.Context, uint64, content.Plaintext) error { return nil }))
			}()
			<-entered

			const shortBudget = 100 * time.Millisecond
			ctx, cancel := context.WithTimeout(context.Background(), shortBudget)
			defer cancel()

			started := time.Now()
			err := reader.ReleaseRevision(ctx, opened.Handle)
			elapsed := time.Since(started)
			close(releaseRead)
			<-readDone
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("release err = %v, want context.DeadlineExceeded", err)
			}
			if elapsed >= time.Second {
				t.Fatalf("contended release extended short deadline to %v", elapsed)
			}
		})
	})

	t.Run("caller cancellation wakes contended acquire", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			reader, source, opened := fixture(t)
			entered, releaseRead := make(chan struct{}), make(chan struct{})
			source.read = func(context.Context, content.LeaseID, content.Range, transfer.RangeSink) error {
				close(entered)
				<-releaseRead
				return context.Canceled
			}
			readDone := make(chan error, 1)
			go func() {
				readDone <- reader.ReadRange(context.Background(), opened.Handle, opened.Descriptor, content.Range{End: 6}, transfer.RangeSinkFunc(func(context.Context, uint64, content.Plaintext) error { return nil }))
			}()
			<-entered

			ctx, cancel := context.WithCancel(context.Background())
			releaseDone := make(chan error, 1)
			go func() {
				releaseDone <- reader.ReleaseRevision(ctx, opened.Handle)
			}()
			synctest.Wait()

			started := time.Now()
			cancel()
			err := <-releaseDone
			elapsed := time.Since(started)
			close(releaseRead)
			<-readDone
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("release err = %v, want context.Canceled", err)
			}
			if elapsed >= time.Second {
				t.Fatalf("canceled contended release stalled for %v", elapsed)
			}
		})
	})
}

func TestStopWakesBlockedReleaseRevision(t *testing.T) {
	t.Run("during contended acquire", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			reader, source, opened := fixture(t)
			entered, releaseRead := make(chan struct{}), make(chan struct{})
			source.read = func(context.Context, content.LeaseID, content.Range, transfer.RangeSink) error {
				close(entered)
				<-releaseRead
				return context.Canceled
			}
			readDone := make(chan error, 1)
			go func() {
				readDone <- reader.ReadRange(context.Background(), opened.Handle, opened.Descriptor, content.Range{End: 6}, transfer.RangeSinkFunc(func(context.Context, uint64, content.Plaintext) error { return nil }))
			}()
			<-entered

			releaseDone := make(chan error, 1)
			go func() {
				releaseDone <- reader.ReleaseRevision(context.Background(), opened.Handle)
			}()
			synctest.Wait()

			started := time.Now()
			reader.Stop()
			err := <-releaseDone
			elapsed := time.Since(started)
			close(releaseRead)
			<-readDone
			if !errors.Is(err, ErrClosed) {
				t.Fatalf("release err = %v, want ErrClosed", err)
			}
			if elapsed >= time.Second {
				t.Fatalf("stopped release stalled in acquire for %v", elapsed)
			}
		})
	})

	t.Run("during remote release wait", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			reader, source, opened := fixture(t)
			entered := make(chan struct{})
			source.releaseCtx = func(ctx context.Context, _ content.LeaseID) error {
				close(entered)
				<-ctx.Done()
				return ctx.Err()
			}

			releaseDone := make(chan error, 1)
			go func() {
				releaseDone <- reader.ReleaseRevision(context.Background(), opened.Handle)
			}()
			<-entered

			started := time.Now()
			reader.Stop()
			err := <-releaseDone
			if !errors.Is(err, ErrClosed) {
				t.Fatalf("release err = %v, want ErrClosed", err)
			}
			if elapsed := time.Since(started); elapsed >= time.Second {
				t.Fatalf("stopped release stalled in remote wait for %v", elapsed)
			}
		})
	})
}

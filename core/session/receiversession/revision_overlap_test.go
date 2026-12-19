package receiversession

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/content"
	"github.com/windshare/windshare/core/session/protocolsession"
	"github.com/windshare/windshare/core/session/revisionaccess"
	"github.com/windshare/windshare/core/transfer"
	"github.com/windshare/windshare/core/transfer/revisionwait"
)

func TestBackgroundReleaseReservationsShareRuntimeCapacity(t *testing.T) {
	client := &receiverRevisionClient{}
	var slots []func()
	for range revisionwait.MaxBackgroundReleases {
		slot := client.tryReserveReleaseOverlap()
		if slot == nil {
			t.Fatal("unexpected serialization on idle runtime")
		}
		slots = append(slots, slot)
	}
	if client.tryReserveReleaseOverlap() != nil {
		t.Fatal("sibling jobs exceeded the shared release window")
	}
	for _, done := range slots {
		done()
	}
	client.opening = int(content.DefaultSessionActiveLeases) - 1
	slot := client.tryReserveReleaseOverlap()
	if slot == nil {
		t.Fatal("idle preview policy consumed the final download slot")
	}
	if client.tryReserveReleaseOverlap() != nil {
		t.Fatal("second job exceeded the default session capacity")
	}
	slot()
	client.stop()
	if client.tryReserveReleaseOverlap() != nil {
		t.Fatal("retired session admitted more background work")
	}
}

func retrySignal(t *testing.T, id protocolsession.ProtocolSessionID) *revisionwait.CapacitySignal {
	t.Helper()
	signal, err := revisionwait.NewCapacitySignal(content.DefaultCapacityRetryAfter, id, 1)
	if err != nil {
		t.Fatal(err)
	}
	return signal
}

func deferredDownload(t *testing.T, runtime *Runtime) *revisionwait.DownloadDeferred {
	t.Helper()
	deferred, ok := revisionwait.MatchDownloadDeferred(runtime.revisions.beginOpen(revisionaccess.OpenDownload))
	if !ok || runtime.revisions.opening != 0 {
		t.Fatal("deferred download consumed an OPEN")
	}
	return deferred
}

func TestReleaseOpportunityIsLocalToOneGeneration(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		lifetime, stop := context.WithCancel(t.Context())
		defer stop()
		id := protocolsession.ProtocolSessionID{1}
		next := protocolsession.ProtocolSessionID{2}
		runtime := &Runtime{lifecycle: testLifecycle{sessionID: id, ctx: lifetime}, revisions: &receiverRevisionClient{}}
		turn, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		signal := retrySignal(t, id)
		for range 2 {
			if err := runtime.revisions.beginOpen(revisionaccess.OpenDownload); err != nil {
				t.Fatal(err)
			}
		}
		if runtime.PrioritizeRevisionRetry(context.Background(), signal) != nil {
			t.Fatal("unbounded retry could stall all subsequent downloads")
		}
		if runtime.PrioritizeRevisionRetry(turn, retrySignal(t, next)) != nil {
			t.Fatal("foreign capacity denial claimed a local release")
		}
		priority := runtime.PrioritizeRevisionRetry(turn, signal)
		if priority == nil {
			t.Fatal("missing priority")
		}
		release := priority.WatchRelease()
		if release == nil {
			t.Fatal("missing release notification")
		}
		runtime.revisions.endOpen()
		select {
		case <-release:
			t.Fatal("one unconfirmed completion hid another pending release")
		default:
		}
		runtime.revisions.endOpen()
		if result := <-release; result != revisionwait.ReleaseUnconfirmed {
			t.Fatalf("local completion produced remote confirmation: %v", result)
		}
		blocked := make(chan error, 1)
		deferred := deferredDownload(t, runtime)
		go func() { blocked <- deferred.Wait(t.Context()) }()
		synctest.Wait()
		replacement := &Runtime{lifecycle: testLifecycle{sessionID: next, ctx: t.Context()}, revisions: &receiverRevisionClient{}}
		if replacement.PrioritizeRevisionRetry(turn, signal) != nil {
			t.Fatal("retired capacity denial claimed priority on replacement generation")
		}
		if replacement.TryReserveReleaseOverlap(id) != nil {
			t.Fatal("retired generation reserved overlap on replacement generation")
		}
		if err := replacement.revisions.beginOpen(revisionaccess.OpenDownload); err != nil || turn.Err() != nil {
			t.Fatal("replacement waited for a retired generation")
		}
		select {
		case <-blocked:
			t.Fatal("turn ended before the preview retry")
		default:
		}
		stop()
		if err := <-blocked; err != nil || turn.Err() != nil {
			t.Fatalf("stopping the generation did not wake downloads: %v", err)
		}
	})
}

type pausedRevisionDecoder struct {
	RecordDecoder
	entered chan struct{}
	proceed chan struct{}
}

func (d pausedRevisionDecoder) DecodeRevision(file catalog.FileID, chunk uint32, data []byte) (content.FileRevisionDescriptor, error) {
	close(d.entered)
	<-d.proceed
	return d.RecordDecoder.DecodeRevision(file, chunk, data)
}

func TestRetryObservesLeaseAlreadyGrantedDuringOpen(t *testing.T) {
	for _, tc := range []struct {
		name    string
		wantErr error
	}{
		{"registered", nil},
		{"compensated", errors.New("rejected descriptor")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newVerticalFixture(t)
				config := f.receiverConfig
				decoder := pausedRevisionDecoder{config.RecordDecoder, make(chan struct{}), make(chan struct{})}
				if tc.wantErr != nil {
					decoder.RecordDecoder = failingRecordDecoder{err: tc.wantErr}
				}
				config.RecordDecoder = decoder
				factory, err := NewFactory(config)
				if err != nil {
					t.Fatal(err)
				}
				trackReceiverFactory(factory)
				sender, receiver := connectVerticalPair(t, f.senderFactory, factory)
				defer sender.Close()
				defer receiver.Close()

				// The sender has charged the lease but the receiver has no handle yet.
				downloads := receiverTransferDependencies{runtime: receiver}
				done := make(chan error, 1)
				go func() {
					opened, err := downloads.OpenRevision(t.Context(), f.fileID)
					if err == nil {
						err = downloads.ReleaseRevision(t.Context(), opened.Handle)
					}
					done <- err
				}()
				select {
				case <-decoder.entered:
				case err := <-done:
					t.Fatalf("open ended before decoding: %v", err)
				}
				turn, yield := context.WithTimeout(t.Context(), time.Second)
				defer yield()
				priority := receiver.PrioritizeRevisionRetry(turn, retrySignal(t, receiver.ProtocolSessionID()))
				if priority == nil {
					close(decoder.proceed)
					t.Fatal("in-flight download prevented priority registration")
				}
				release := priority.WatchRelease()
				close(decoder.proceed)
				if err := <-done; !errors.Is(err, tc.wantErr) {
					t.Fatalf("open/cleanup: %v", err)
				}
				select {
				case result := <-release:
					if result != revisionwait.ReleaseConfirmed {
						t.Fatalf("missing authenticated release: %v", result)
					}
				default:
					t.Fatal("missed the release of an in-flight OPEN")
				}
			})
		})
	}
}

func TestIdleRetryProtectsAdmissionWithoutWaitingForRelease(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		id := protocolsession.ProtocolSessionID{1}
		client := &receiverRevisionClient{}
		runtime := &Runtime{lifecycle: testLifecycle{sessionID: id, ctx: t.Context()}, revisions: client}
		// A worker can still hold its permit after the remote release was acknowledged.
		returnPermit := runtime.TryReserveReleaseOverlap(id)
		defer returnPermit()
		turn, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		signal := retrySignal(t, id)
		priority := runtime.PrioritizeRevisionRetry(turn, signal)
		if priority == nil || priority.WatchRelease() != nil {
			t.Fatal("idle turn needs priority but has no release to await")
		}
		if runtime.PrioritizeRevisionRetry(turn, signal) != nil {
			t.Fatal("competing retry displaced the active turn")
		}
		deferred := deferredDownload(t, runtime)
		if err := client.beginOpen(revisionaccess.OpenRefresh); err != nil {
			t.Fatal("in-progress read blocked on priority")
		}
		if err := deferred.Wait(t.Context()); err != nil || !errors.Is(turn.Err(), context.DeadlineExceeded) {
			t.Fatalf("idle turn did not expire: %v", err)
		}
		if err := client.beginOpen(revisionaccess.OpenDownload); err != nil || client.opening != 2 {
			t.Fatalf("download admission after expiry: %v opening=%d", err, client.opening)
		}
	})
}

func TestDownloadAndPreviewCanCancelIndependently(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		id := protocolsession.ProtocolSessionID{1}
		runtime := &Runtime{lifecycle: testLifecycle{sessionID: id, ctx: t.Context()}, revisions: &receiverRevisionClient{releasing: 1}}
		turn, yield := context.WithTimeout(t.Context(), time.Second)
		defer yield()
		priority := runtime.PrioritizeRevisionRetry(turn, retrySignal(t, id))
		if priority == nil || priority.WatchRelease() == nil {
			t.Fatal("inline release invisible")
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		start := time.Now()
		first, second := make(chan error, 1), make(chan error, 1)
		a, b := deferredDownload(t, runtime), deferredDownload(t, runtime)
		go func() { first <- a.Wait(ctx) }()
		go func() { second <- b.Wait(t.Context()) }()
		synctest.Wait()
		cancel()
		if err := <-first; !errors.Is(err, context.Canceled) {
			t.Fatalf("download cancellation: %v", err)
		}
		synctest.Wait()
		select {
		case <-second:
			t.Fatal("canceled download released sibling")
		default:
		}
		yield()
		if err := <-second; err != nil || time.Since(start) != 0 {
			t.Fatalf("preview cancellation: %v", err)
		}
	})
}

type heldFileReleases struct {
	receiverTransferDependencies
	opened  chan catalog.FileID
	resume  chan struct{}
	release chan struct{}
}

func (c *heldFileReleases) OpenRevision(ctx context.Context, file catalog.FileID) (transfer.OpenedRevision, error) {
	opened, err := c.receiverTransferDependencies.OpenRevision(ctx, file)
	if err == nil {
		c.opened <- file
		select {
		case <-c.resume:
		case <-ctx.Done():
		}
	}
	return opened, err
}

func (c *heldFileReleases) ReleaseRevision(ctx context.Context, handle transfer.RevisionHandle) error {
	select {
	case <-c.release:
	case <-ctx.Done():
	}
	return c.receiverTransferDependencies.ReleaseRevision(ctx, handle)
}

func TestFolderTransferYieldsNextOpenToWaitingPreview(t *testing.T) {
	type registration uint8
	const (
		duringRelease registration = iota
		beforeRelease
		afterConfirmation
	)
	for _, tc := range []struct {
		register     registration
		name         string
		slots        uint64
		before, late int
	}{
		{beforeRelease, "before release starts", 0, int(content.DefaultSessionActiveLeases) - 1, 0},
		{afterConfirmation, "after release confirmed", 0, int(content.DefaultSessionActiveLeases) - 2, 0},
		{duringRelease, "two sender slots", 2, 0, 0},
		{duringRelease, "default with late reader", 0, int(content.DefaultSessionActiveLeases) - 3, 1},
		{duringRelease, "default without speculative preview reservation", 0, int(content.DefaultSessionActiveLeases) - 2, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const files = 3
				pool := content.DefaultHandlePoolConfig()
				if tc.slots > 0 {
					pool.Limits = content.CapacityLimits{StableHandles: tc.slots, ActiveLeases: tc.slots}
				}
				f := newCapacityFixtureWithPool(t, files, pool)
				sender, receiver := connectVerticalPair(t, f.senderFactory, f.receiverFactory)
				defer sender.Close()
				defer receiver.Close()
				intent := syntheticCapacityReceiveIntent(t, f.share, f.syntheticRoot)
				id, err := transfer.NewTransferJobID()
				if err != nil {
					t.Fatal(err)
				}
				output := newSyntheticCapacityOutput(t, intent)
				deps := receiverTransferDependencies{runtime: receiver}
				client := &heldFileReleases{receiverTransferDependencies: deps, opened: make(chan catalog.FileID, files),
					resume: make(chan struct{}), release: make(chan struct{})}
				wait, err := newReceiverRevisionWait(receiver)
				if err != nil {
					t.Fatal(err)
				}
				job, err := transfer.NewTransferJob(transfer.TransferJobConfig{
					ReceiveIntent: intent, JobID: id, Session: receiver, Catalog: deps,
					Revisions: client, Blocks: deps, RevisionWait: wait, Materializer: output,
				})
				if err != nil {
					t.Fatal(err)
				}

				ctx := t.Context()
				done := make(chan transfer.JobResult, 1)
				go func() { done <- job.Run(ctx) }()
				nextFile := func() catalog.FileID {
					t.Helper()
					synctest.Wait()
					select {
					case file := <-client.opened:
						return file
					default:
						t.Fatal("download waited for a speculative preview before any contention")
						return catalog.FileID{}
					}
				}
				file := nextFile()
				var held []transfer.RevisionHandle
				hold := func(count int) {
					t.Helper()
					for range count {
						opened, err := deps.OpenRevision(ctx, file)
						if err != nil {
							t.Fatal(err)
						}
						held = append(held, opened.Handle)
					}
				}
				hold(tc.before)
				if tc.register != beforeRelease {
					client.resume <- struct{}{}
					nextFile()
					// A reader can arrive after the first file's overlap decision.
					hold(tc.late)
				}
				_, err = deps.OpenRevisionFor(ctx, file, revisionaccess.OpenInteractive)
				busy, ok := revisionwait.MatchCapacitySignal(err)
				if !ok {
					t.Fatalf("expected authenticated capacity denial, got %v", err)
				}
				if tc.register == afterConfirmation {
					client.release <- struct{}{}
					synctest.Wait()
				}
				turn, yield := context.WithTimeout(ctx, 2*time.Second)
				defer yield()
				priority := receiver.PrioritizeRevisionRetry(turn, busy)
				if priority == nil {
					t.Fatal("priority depends on release timing")
				}
				start := time.Now()
				close(client.resume)
				if tc.register != afterConfirmation {
					client.release <- struct{}{}
				}
				synctest.Wait()
				if len(client.opened) != 0 {
					t.Fatal("next file consumed the opportunity during mandatory backoff")
				}
				waiter, err := revisionwait.NewWaiter(*wait)
				if err != nil {
					t.Fatal(err)
				}
				outcome, err := waiter.WaitInteractive(ctx, busy, nil, nil)
				if err != nil || outcome != revisionwait.WaitRetry || time.Since(start) != busy.RetryAfter() {
					t.Fatalf("wait=%v err=%v elapsed=%v", outcome, err, time.Since(start))
				}
				// Prior confirmations cannot fund another probe. Even without a
				// pending RPC the remaining active handles may later release.
				watch := priority.WatchRelease()
				if watch == nil {
					t.Fatal("active handle lost its future release")
				}
				select {
				case <-watch:
					t.Fatal("replayed a release from before the probe")
				default:
				}
				preview, err := deps.OpenRevisionFor(ctx, file, revisionaccess.OpenInteractive)
				if err != nil {
					t.Fatalf("preview lost the confirmed release: %v", err)
				}
				// Retire the remaining handles before checking download recovery
				// so a fresh denial cannot hide an ordering failure.
				close(client.release)
				synctest.Wait()
				held = append(held, preview.Handle)
				for _, handle := range held {
					if err := deps.ReleaseRevision(ctx, handle); err != nil {
						t.Error(err)
					}
				}
				select {
				case outcome := <-watch:
					if outcome != revisionwait.ReleaseConfirmed {
						t.Fatalf("release: %v", outcome)
					}
				default:
					t.Fatal("newly confirmed release did not reach the probe")
				}
				yield()
				result := <-done
				if result.Outcome != transfer.DirectTreeOutcomeSuccess || result.SucceededFiles != files ||
					result.Progress.CapacityWait.Attempts != 0 || len(result.RevisionCleanupFailures) != 0 {
					t.Fatalf("published=%d wait=%+v cleanup=%v cause=%v", result.SucceededFiles, result.Progress.CapacityWait, result.RevisionCleanupFailures, result.TerminationCause)
				}
				if used := f.revisionStore.CapacitySnapshot().Process().Used(); used != (content.CapacityUsage{}) {
					t.Fatalf("leaked capacity: %+v", used)
				}
			})
		})
	}
}

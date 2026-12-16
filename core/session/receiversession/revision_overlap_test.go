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

func TestReleaseOpportunityIsLocalToOneGeneration(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		lifetime, stop := context.WithCancel(t.Context())
		defer stop()
		id := protocolsession.ProtocolSessionID{1}
		next := protocolsession.ProtocolSessionID{2}
		runtime := &Runtime{lifecycle: testLifecycle{sessionID: id, ctx: lifetime}, revisions: &receiverRevisionClient{}}
		turn, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		if runtime.PrioritizeRevisionRetry(turn, id) != nil {
			t.Fatal("no release is pending")
		}
		first := runtime.TryReserveReleaseOverlap(id)
		last := runtime.TryReserveReleaseOverlap(id)
		if runtime.PrioritizeRevisionRetry(context.Background(), id) != nil {
			t.Fatal("unbounded retry could stall all subsequent downloads")
		}
		if runtime.PrioritizeRevisionRetry(turn, next) != nil {
			t.Fatal("foreign capacity denial claimed a local release")
		}
		release := runtime.PrioritizeRevisionRetry(turn, id)
		if release == nil {
			t.Fatal("missing release notification")
		}
		first()
		select {
		case <-release:
			t.Fatal("one unconfirmed completion hid another pending release")
		default:
		}
		last()
		if result := <-release; result != revisionwait.ReleaseUnconfirmed {
			t.Fatalf("local completion produced remote confirmation: %v", result)
		}
		blocked := make(chan error, 1)
		go func() { blocked <- runtime.WaitForDownloadOpen(t.Context()) }()
		synctest.Wait()
		replacement := &Runtime{lifecycle: testLifecycle{sessionID: next, ctx: t.Context()}, revisions: &receiverRevisionClient{}}
		if err := replacement.WaitForDownloadOpen(t.Context()); err != nil || turn.Err() != nil {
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

func TestDownloadAndPreviewCanCancelIndependently(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		id := protocolsession.ProtocolSessionID{1}
		runtime := &Runtime{lifecycle: testLifecycle{sessionID: id, ctx: t.Context()}, revisions: &receiverRevisionClient{releasing: 1}}
		turn, yield := context.WithTimeout(t.Context(), time.Second)
		defer yield()
		if runtime.PrioritizeRevisionRetry(turn, id) == nil {
			t.Fatal("inline release invisible")
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		start := time.Now()
		first, second := make(chan error, 1), make(chan error, 1)
		go func() { first <- runtime.WaitForDownloadOpen(ctx) }()
		go func() { second <- runtime.WaitForDownloadOpen(t.Context()) }()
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
	for _, tc := range []struct {
		name         string
		slots        uint64
		before, late int
	}{
		{"two sender slots", 2, 0, 0},
		{"default with late reader", 0, int(content.DefaultSessionActiveLeases) - 3, 1},
		{"default without speculative preview reservation", 0, int(content.DefaultSessionActiveLeases) - 2, 0},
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
				client.resume <- struct{}{}
				nextFile()
				// A reader can arrive after the first file's overlap decision.
				hold(tc.late)
				_, err = deps.OpenRevision(ctx, file)
				busy, ok := revisionwait.MatchCapacitySignal(err)
				if !ok {
					t.Fatalf("expected authenticated capacity denial, got %v", err)
				}
				turn, yield := context.WithTimeout(ctx, 2*time.Second)
				defer yield()
				release := receiver.PrioritizeRevisionRetry(turn, busy.ProtocolSession())
				if release == nil {
					t.Fatal("pending cleanup was invisible to preview")
				}
				start := time.Now()
				client.release <- struct{}{}
				synctest.Wait()
				close(client.resume)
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
				if result := <-release; result != revisionwait.ReleaseConfirmed {
					t.Fatalf("expected authenticated release, got %v", result)
				}
				preview, err := deps.OpenRevision(ctx, file)
				if err != nil {
					t.Fatalf("preview lost the confirmed release: %v", err)
				}
				// Make a second slot available before letting the next download OPEN race.
				close(client.release)
				synctest.Wait()
				yield()
				held = append(held, preview.Handle)
				for _, handle := range held {
					if err := deps.ReleaseRevision(ctx, handle); err != nil {
						t.Error(err)
					}
				}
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

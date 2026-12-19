package receivercontinuation

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/content"
	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/framechannel"

	"github.com/windshare/windshare/core/session"
	"github.com/windshare/windshare/core/session/catalogflow"
	receiversession "github.com/windshare/windshare/core/session/receiversession"
	"github.com/windshare/windshare/core/transfer"
	"github.com/windshare/windshare/core/transfer/ordinaryoutput"
)

func TestInterruptedRangeRetainsOnlyAuthenticatedDeliveredIntervals(t *testing.T) {
	f := newFixture(t)
	runtime, channel := f.connect()
	var count atomic.Int32
	s, _ := New(context.Background(), runtime, func(context.Context, *receiversession.Runtime) (*receiversession.Runtime, error) {
		count.Add(1)
		next, _ := f.connect()
		return next, nil
	})
	defer s.Close()
	entries := readDirectoryEntries(t, context.Background(), s, runtime.Descriptor().SyntheticRoot())
	if len(entries) != 1 {
		t.Fatalf("entries=%v", entries)
	}
	file, isFile := entries[0].FileID()
	if !isFile {
		t.Fatal("source is not file")
	}
	opened, err := s.OpenRevision(context.Background(), file)
	if err != nil {
		t.Fatal(err)
	}
	written := make([]byte, len(f.payload))
	covered := make([]bool, len(f.payload))
	var mu sync.Mutex
	var cut sync.Once
	sink := transfer.RangeSinkFunc(func(_ context.Context, offset uint64, data content.Plaintext) error {
		mu.Lock()
		defer mu.Unlock()
		data.CopyTo(written[offset:])
		for index := range data.Len() {
			position := int(offset) + index
			if covered[position] {
				t.Errorf("duplicate useful byte at %d", position)
			}
			covered[position] = true
		}
		cut.Do(func() { _ = channel.Close() })
		return nil
	})
	err = s.ReadRange(context.Background(), opened.Handle, opened.Descriptor, content.Range{End: opened.Descriptor.ExactSize()}, sink)
	if err != nil {
		t.Fatal(err)
	}
	if count.Load() != 1 || !bytes.Equal(written, f.payload) {
		t.Fatalf("replacement=%d output=%d", count.Load(), len(written))
	}
	if owner := s.RevisionSessionID(opened.Handle); owner != s.ProtocolSessionID() || owner == runtime.ProtocolSessionID() {
		t.Fatalf("refreshed handle retained the wrong generation: %v", owner)
	}
	if err = s.ReleaseRevision(context.Background(), opened.Handle); err != nil {
		t.Fatal(err)
	}
	if owner := s.RevisionSessionID(opened.Handle); !owner.IsZero() {
		t.Fatalf("released handle still has an owner: %v", owner)
	}
	if err = s.ReleaseRevision(context.Background(), opened.Handle); !errors.Is(err, content.ErrInvalidLease) {
		t.Fatal(err)
	}
	if err = s.ReadRange(context.Background(), opened.Handle, opened.Descriptor, content.Range{End: 1}, sink); !errors.Is(err, content.ErrInvalidLease) {
		t.Fatal(err)
	}
}

func TestReplacementRevisionDriftRejectsRetainedProgress(t *testing.T) {
	f := newFixture(t, true)
	runtime, wire := f.connect()
	s, err := New(context.Background(), runtime, func(context.Context, *receiversession.Runtime) (*receiversession.Runtime, error) {
		wire.sender.Close()
		replacement := f.filename + ".replacement"
		if writeErr := os.WriteFile(replacement, []byte("changed revision after network loss"), 0600); writeErr != nil {
			return nil, writeErr
		}
		if renameErr := os.Rename(replacement, f.filename); renameErr != nil {
			return nil, renameErr
		}
		next, _ := f.connect()
		return next, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	rootEntries := readDirectoryEntries(t, context.Background(), s, runtime.Descriptor().SyntheticRoot())
	directory, _ := rootEntries[0].DirectoryID()
	childEntries := readDirectoryEntries(t, context.Background(), s, directory)
	file, _ := childEntries[0].FileID()
	opened, err := s.OpenRevision(context.Background(), file)
	if err != nil {
		t.Fatal(err)
	}
	first := content.Range{End: 1024}
	var delivered uint64
	sink := transfer.RangeSinkFunc(func(_ context.Context, _ uint64, data content.Plaintext) error {
		delivered += uint64(data.Len())
		return nil
	})
	if err = s.ReadRange(context.Background(), opened.Handle, opened.Descriptor, first, sink); err != nil {
		t.Fatal(err)
	}
	dependencies, _ := runtime.TransferDependencies()
	if err = dependencies.ReleaseRevision(context.Background(), opened.Handle); err != nil {
		t.Fatal(err)
	}
	_ = wire.Close()
	<-runtime.Done()
	err = s.ReadRange(context.Background(), opened.Handle, opened.Descriptor, content.Range{Offset: first.End, End: opened.Descriptor.ExactSize()}, sink)
	if !errors.Is(err, content.ErrRevisionStale) || delivered != first.End {
		t.Fatalf("drift=%v delivered=%d", err, delivered)
	}
	if owner := s.RevisionSessionID(opened.Handle); owner != runtime.ProtocolSessionID() || owner == s.ProtocolSessionID() {
		t.Fatalf("rejected refresh changed the lease owner: %v", owner)
	}
	if err = s.ReleaseRevision(context.Background(), opened.Handle); err != nil {
		t.Fatal(err)
	}
}

type retireOnNthSendChannel struct {
	framechannel.Channel
	wire      *pipeChannel
	remaining atomic.Int32
}

func (c *retireOnNthSendChannel) Send(ctx context.Context, frame framechannel.Frame) error {
	if c.remaining.Add(-1) == 0 {
		_ = c.wire.Close()
		return framechannel.RetireSend(io.ErrClosedPipe)
	}
	return c.Channel.Send(ctx, frame)
}

func TestRefreshRevisionDriftSurvivesImmediatePathRetirement(t *testing.T) {
	f := newFixture(t)
	runtime, wire := f.connect()
	var replacements atomic.Int32
	var retiredReplacement *receiversession.Runtime
	s, err := New(t.Context(), runtime, func(context.Context, *receiversession.Runtime) (*receiversession.Runtime, error) {
		if replacements.Add(1) > 1 {
			return nil, errors.New("unexpected reconnection after authenticated revision drift")
		}
		sender, nextWire := newPipe()
		gate := &retireOnNthSendChannel{Channel: sender, wire: nextWire}
		next := f.connectChannels(gate, nextWire)
		// Allow OpenRevision's reply through, then retire the path on the
		// discarded handle's ReleaseRevision reply inside binding.refresh.
		gate.remaining.Store(2)
		retiredReplacement = next
		return next, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	entries := readDirectoryEntries(t, t.Context(), s, runtime.Descriptor().SyntheticRoot())
	file, _ := entries[0].FileID()
	opened, err := s.OpenRevision(t.Context(), file)
	if err != nil {
		t.Fatal(err)
	}
	first := content.Range{End: 1024}
	sink := transfer.RangeSinkFunc(func(context.Context, uint64, content.Plaintext) error { return nil })
	if err = s.ReadRange(t.Context(), opened.Handle, opened.Descriptor, first, sink); err != nil {
		t.Fatal(err)
	}
	dependencies, _ := runtime.TransferDependencies()
	if err = dependencies.ReleaseRevision(t.Context(), opened.Handle); err != nil {
		t.Fatal(err)
	}
	_ = wire.Close()
	<-runtime.Done()

	// Model a prior descriptor whose source timestamp no longer matches what the
	// replacement generation opens, so binding.refresh produces RevisionReopenedError
	// with RevisionComparisonMismatch and releases the newly opened handle.
	modified := opened.Descriptor.ModifiedTime()
	priorModified, err := catalog.NewModifiedTime(modified.Seconds()-1, modified.Nanoseconds(), modified.Precision())
	if err != nil {
		t.Fatal(err)
	}
	priorDescriptor, err := content.NewFileRevisionDescriptor(
		opened.Descriptor.ShareInstance(), file, opened.Descriptor.FileRevision(),
		opened.Descriptor.Geometry(), priorModified,
	)
	if err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	s.leases[opened.Handle].opened.Descriptor = priorDescriptor
	s.mu.Unlock()

	err = s.ReadRange(t.Context(), opened.Handle, priorDescriptor, content.Range{Offset: first.End, End: priorDescriptor.ExactSize()}, sink)
	reopened, ok := errors.AsType[*content.RevisionReopenedError](err)
	if !ok || !errors.Is(err, content.ErrRevisionStale) {
		t.Fatalf("path retirement hid source drift: %v", err)
	}
	if replacements.Load() != 1 || retiredReplacement == nil || !retiredReplacement.PathsExhausted() {
		t.Fatalf("replacements=%d retired=%v", replacements.Load(), retiredReplacement != nil && retiredReplacement.PathsExhausted())
	}
	if err = s.ReleaseRevision(t.Context(), opened.Handle); err != nil {
		t.Fatalf("retired replacement release poisoned cleanup: %v", err)
	}

	// Verify recoverRefreshFailure directly preserves RevisionReopenedError on a
	// retired runtime while still honoring caller cancellation.
	retry, got := s.recoverRefreshFailure(t.Context(), retiredReplacement, reopened)
	if retry || got != reopened || replacements.Load() != 1 {
		t.Fatalf("recoverRefreshFailure retried or replaced reopen: retry=%v err=%v replacements=%d", retry, got, replacements.Load())
	}
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if retry, got = s.recoverRefreshFailure(canceled, retiredReplacement, reopened); retry || !errors.Is(got, context.Canceled) {
		t.Fatalf("recoverRefreshFailure ignored caller cancellation: retry=%v err=%v", retry, got)
	}
}

func TestFreshLeaseCannotCertifyDifferentRetainedRevision(t *testing.T) {
	f := newFixture(t)
	previous, _ := f.connect()
	next, _ := f.connect()
	dependencies, _ := previous.TransferDependencies()
	entries := readDirectoryEntries(t, context.Background(), dependencies, previous.Descriptor().SyntheticRoot())
	file, _ := entries[0].FileID()
	opened, err := dependencies.OpenRevision(context.Background(), file)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = dependencies.ReleaseRevision(context.Background(), opened.Handle) }()
	changedRevision := opened.Descriptor.FileRevision()
	changedRevision[0] ^= 1
	changed, err := content.NewFileRevisionDescriptor(opened.Descriptor.ShareInstance(), file, changedRevision, opened.Descriptor.Geometry(), opened.Descriptor.ModifiedTime())
	if err != nil {
		t.Fatal(err)
	}
	binding := &revisionLease{runtime: previous, opened: opened}
	if err = binding.refresh(context.Background(), next, changed); !errors.Is(err, content.ErrRevisionReopened) || errors.Is(err, content.ErrRevisionDrift) {
		t.Fatalf("fresh lease accepted changed immutable revision: %v", err)
	}
	if binding.runtime != previous || binding.opened != opened {
		t.Fatal("rejected lease replaced retained binding")
	}
}

func TestConcurrentRecoveryJoinsOneFlightAndRejectsReusedSession(t *testing.T) {
	f := newFixture(t)
	runtime, channel := f.connect()
	entered, release := make(chan struct{}), make(chan struct{})
	var count atomic.Int32
	s, _ := New(context.Background(), runtime, func(context.Context, *receiversession.Runtime) (*receiversession.Runtime, error) {
		count.Add(1)
		close(entered)
		<-release
		next, _ := f.connect()
		return next, nil
	})
	defer s.Close()
	_ = channel.Close()
	<-runtime.Done()
	results := make(chan error, 20)
	for range 20 {
		go func() { results <- s.recover(context.Background(), runtime) }()
	}
	<-entered
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if err := s.recover(canceled, runtime); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	close(release)
	for range 20 {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
	if count.Load() != 1 {
		t.Fatalf("replacement flights=%d", count.Load())
	}
	if err := s.recover(context.Background(), runtime); err != nil {
		t.Fatal(err)
	}
	bad, wire := f.connect()
	rejected, _ := New(context.Background(), bad, func(context.Context, *receiversession.Runtime) (*receiversession.Runtime, error) {
		return bad, nil
	})
	defer rejected.Close()
	_ = wire.Close()
	<-bad.Done()
	if err := rejected.recover(context.Background(), bad); !errors.Is(err, ErrReplacement) {
		t.Fatal(err)
	}
	if err := rejected.recover(context.Background(), bad); !errors.Is(err, ErrReplacement) {
		t.Fatal(err)
	}
}

type failedCursor struct{}

func (failedCursor) Next(context.Context) (catalog.CatalogPage, bool, error) {
	return catalog.CatalogPage{}, false, session.ErrRuntimeClosed
}
func (failedCursor) Close() error { return nil }

func TestCatalogReplayPreservesCommitmentAndGenerationFence(t *testing.T) {
	f := newFixture(t)
	runtime, wire := f.connect()
	s, _ := New(context.Background(), runtime, func(context.Context, *receiversession.Runtime) (*receiversession.Runtime, error) {
		next, _ := f.connect()
		return next, nil
	})
	defer s.Close()
	cursor, err := s.OpenDirectoryPages(context.Background(), runtime.Descriptor().SyntheticRoot(), catalog.PageReadOnDemand)
	if err != nil {
		t.Fatal(err)
	}
	first, exists, err := cursor.Next(context.Background())
	if err != nil || !exists {
		t.Fatal(err)
	}
	original := s.ProtocolSessionID()
	c := cursor.(*directoryCursor)
	_ = c.cursor.Close()
	c.cursor = failedCursor{}
	_ = wire.Close()
	<-runtime.Done()
	if _, exists, err = cursor.Next(context.Background()); err != nil || exists {
		t.Fatalf("replayed end exists=%v err=%v", exists, err)
	}
	if c.commitment != first.Commitment() {
		t.Fatal("recovery changed prior page")
	}
	if err = cursor.Close(); err != nil {
		t.Fatal(err)
	}
	if err = cursor.Close(); err != nil {
		t.Fatal(err)
	}
	if _, _, err = cursor.Next(context.Background()); !errors.Is(err, session.ErrRuntimeClosed) {
		t.Fatal(err)
	}
	next, err := s.WaitSessionChange(context.Background(), original)
	if err != nil || next.IsZero() || next == original {
		t.Fatalf("next=%x err=%v", next, err)
	}
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err = s.WaitSessionChange(canceled, s.ProtocolSessionID()); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	rules, _ := transfer.NewSelectionRules(true, nil)
	selection, _ := transfer.NewSelectionSpec(runtime.Descriptor().ShareInstance(), runtime.Descriptor().SyntheticRoot(), rules)
	if _, err = s.ResolveOrdinaryOutputShape(context.Background(), selection, ordinaryoutput.DefaultShapeProbeBudgetV1); err != nil {
		t.Fatal(err)
	}
	// First OpenDirectoryPages after ResolveOrdinaryOutputShape consumes the prefetched root page,
	// including continuous discovery reads.
	prefetched, err := s.OpenDirectoryPages(context.Background(), runtime.Descriptor().SyntheticRoot(), catalog.PageReadContinuous)
	if err != nil {
		t.Fatal(err)
	}
	if page, exists, err := prefetched.Next(context.Background()); err != nil || !exists || page.Commitment() != first.Commitment() {
		t.Fatalf("prefetched root = (%v, %v, %v)", page.Commitment(), exists, err)
	}
	if err := prefetched.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err = s.OpenDirectoryPages(context.Background(), runtime.Descriptor().SyntheticRoot(), catalog.PageReadMode(99)); !errors.Is(err, catalogflow.ErrInvalidRequest) {
		t.Fatalf("invalid PageReadMode err = %v, want ErrInvalidRequest", err)
	}
	if _, err = s.OpenDirectoryPages(canceled, runtime.Descriptor().SyntheticRoot(), catalog.PageReadMode(99)); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled OpenDirectoryPages err = %v, want context.Canceled", err)
	}
	if _, err = s.OpenDirectoryPagesLive(canceled, runtime.Descriptor().SyntheticRoot()); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled OpenDirectoryPagesLive err = %v, want context.Canceled", err)
	}
	if _, err = s.ResolveOrdinaryOutputShape(context.Background(), transfer.SelectionSpec{}, ordinaryoutput.DefaultShapeProbeBudgetV1); err == nil {
		t.Fatal("invalid selection accepted")
	}
	if _, err = s.NewTransferJob(transfer.ReceiveIntent{}, transfer.TransferJobID{}, nil, diagnostics.Sink{}); !errors.Is(err, transfer.ErrInvalidTransferJob) {
		t.Fatal(err)
	}
}

func TestCanceledDirectoryReopenAfterSessionReplacement(t *testing.T) {
	f := newFixture(t, true)
	// The fixture already has one file, so adding a full page leaves a second page to fetch.
	for i := range catalog.MaxCatalogPageEntries {
		name := filepath.Join(filepath.Dir(f.filename), fmt.Sprintf("sibling-%d", i))
		if err := os.WriteFile(name, nil, 0600); err != nil {
			t.Fatal(err)
		}
	}

	initial, wire := f.connect()
	s, err := New(t.Context(), initial, func(context.Context, *receiversession.Runtime) (*receiversession.Runtime, error) {
		next, _ := f.connect()
		return next, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	root := readDirectoryEntries(t, t.Context(), s, initial.Descriptor().SyntheticRoot())
	directory, _ := root[0].DirectoryID()
	cursor, err := s.OpenDirectoryPagesLive(t.Context(), directory)
	if err != nil {
		t.Fatal(err)
	}
	first, ok, err := cursor.Next(t.Context())
	if err != nil || !ok || first.Terminal() {
		t.Fatalf("expected a nonterminal first page, ok=%v err=%v", ok, err)
	}

	// A parked browse cursor can outlive its session when the engine reconnects in the background.
	_ = wire.Close()
	if _, err := s.WaitSessionChange(t.Context(), initial.ProtocolSessionID()); err != nil {
		t.Fatal(err)
	}
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if _, ok, err := cursor.Next(canceled); ok || !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled page turn: ok=%v err=%v", ok, err)
	}
	if err := cursor.Close(); err != nil {
		t.Fatal(err)
	}

	retry, err := s.OpenDirectoryPagesLive(t.Context(), directory)
	if err != nil {
		t.Fatal(err)
	}
	pages := readAllCursorPages(t, retry)
	if len(pages) != 2 || pages[0].Commitment() != first.Commitment() || !pages[1].Terminal() {
		t.Fatalf("retry did not return the same complete directory, pages=%d", len(pages))
	}
}

type countingSendChannel struct {
	framechannel.Channel
	sends atomic.Int32
}

func (c *countingSendChannel) Send(ctx context.Context, frame framechannel.Frame) error {
	c.sends.Add(1)
	return c.Channel.Send(ctx, frame)
}

func TestOpenDirectoryPagesLiveBypassesAndPreservesPrefetch(t *testing.T) {
	f := newFixture(t)
	senderCh, receiverCh := newPipe()
	counted := &countingSendChannel{Channel: senderCh}
	runtime := f.connectChannels(counted, receiverCh)
	s, err := New(t.Context(), runtime, func(context.Context, *receiversession.Runtime) (*receiversession.Runtime, error) {
		return nil, errors.New("unexpected replacement")
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	root := runtime.Descriptor().SyntheticRoot()
	rules, _ := transfer.NewSelectionRules(true, nil)
	selection, _ := transfer.NewSelectionSpec(runtime.Descriptor().ShareInstance(), root, rules)
	if _, err := s.ResolveOrdinaryOutputShape(t.Context(), selection, ordinaryoutput.DefaultShapeProbeBudgetV1); err != nil {
		t.Fatal(err)
	}

	// OpenDirectoryPagesLive must bypass the transfer prefetch entry without consuming it.
	beforeLive := counted.sends.Load()
	live, err := s.OpenDirectoryPagesLive(t.Context(), root)
	if err != nil {
		t.Fatal(err)
	}
	livePage, exists, err := live.Next(t.Context())
	if err != nil || !exists {
		t.Fatalf("live root page = (%v, %v)", exists, err)
	}
	if err := live.Close(); err != nil {
		t.Fatal(err)
	}
	if counted.sends.Load() <= beforeLive {
		t.Fatalf("OpenDirectoryPagesLive sent no wire frames: before=%d after=%d", beforeLive, counted.sends.Load())
	}

	// A subsequent OpenDirectoryPages consumer must still hit the untouched prefetch entry.
	beforePrefetch := counted.sends.Load()
	prefetched, err := s.OpenDirectoryPages(t.Context(), root, catalog.PageReadContinuous)
	if err != nil {
		t.Fatal(err)
	}
	prefetchedPage, exists, err := prefetched.Next(t.Context())
	if err != nil || !exists || prefetchedPage.Commitment() != livePage.Commitment() {
		t.Fatalf("prefetched root = (%v, %v, %v)", prefetchedPage.Commitment(), exists, err)
	}
	if err := prefetched.Close(); err != nil {
		t.Fatal(err)
	}
	if counted.sends.Load() != beforePrefetch {
		t.Fatalf("OpenDirectoryPages after live open sent %d wire frames, want 0 (prefetch hit)", counted.sends.Load()-beforePrefetch)
	}
}

func TestRemainingIntervalsDoNotRetainPayloadOrConsumeFailedWrites(t *testing.T) {
	failure := errors.New("output paused")
	sink := &remainingSink{target: transfer.RangeSinkFunc(func(context.Context, uint64, content.Plaintext) error { return failure }), missing: []content.Range{{Offset: 3, End: 20}}}
	if err := sink.WriteRange(context.Background(), 5, content.BorrowPlaintext([]byte("abc"))); !errors.Is(err, failure) {
		t.Fatal(err)
	}
	if got := sink.ranges(); len(got) != 1 || got[0].Offset != 3 || got[0].End != 20 {
		t.Fatal(got)
	}
	sink.target = transfer.RangeSinkFunc(func(context.Context, uint64, content.Plaintext) error { return nil })
	_ = sink.WriteRange(context.Background(), 6, content.BorrowPlaintext([]byte("abc")))
	_ = sink.WriteRange(context.Background(), 3, content.BorrowPlaintext([]byte("abc")))
	_ = sink.WriteRange(context.Background(), 12, content.BorrowPlaintext([]byte("abcdefgh")))
	got := sink.ranges()
	if len(got) != 1 || got[0] != (content.Range{Offset: 9, End: 12}) {
		t.Fatal(got)
	}
}

func TestFenceRecoveryCancellationJoinsReplacementOwner(t *testing.T) {
	f := newFixture(t)
	runtime, wire := f.connect()
	entered := make(chan struct{})
	s, _ := New(context.Background(), runtime, func(ctx context.Context, _ *receiversession.Runtime) (*receiversession.Runtime, error) {
		close(entered)
		<-ctx.Done()
		return nil, ctx.Err()
	})
	expected := s.ProtocolSessionID()
	_ = wire.Close()
	<-runtime.Done()
	result := make(chan error, 1)
	go func() { _, err := s.WaitSessionChange(context.Background(), expected); result <- err }()
	<-entered
	s.Close()
	select {
	case err := <-result:
		if err == nil {
			t.Fatal("closed continuation did not terminate wait")
		}
	case <-time.After(time.Second):
		t.Fatal("replacement did not join")
	}
}

func TestCloseBlocksPostCloseRecoveryAndCallerCancelPreservesLiveSession(t *testing.T) {
	t.Run("post_close_rejects_recovery_and_cursor_unwind", func(t *testing.T) {
		f := newFixture(t)
		runtime, wire := f.connect()
		var replacements atomic.Int32
		s, err := New(t.Context(), runtime, func(context.Context, *receiversession.Runtime) (*receiversession.Runtime, error) {
			replacements.Add(1)
			next, _ := f.connect()
			return next, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		cursor, err := s.OpenDirectoryPages(t.Context(), runtime.Descriptor().SyntheticRoot(), catalog.PageReadOnDemand)
		if err != nil {
			t.Fatal(err)
		}
		c := cursor.(*directoryCursor)
		_ = c.cursor.Close()
		c.cursor = failedCursor{}

		_ = wire.Close()
		<-runtime.Done()
		if !runtime.PathsExhausted() {
			t.Fatal("expected retired runtime paths to be exhausted")
		}

		// Close with flight == nil must permanently fence subsequent recovery calls.
		s.Close()

		if err := s.recover(context.Background(), runtime); !errors.Is(err, context.Canceled) {
			t.Fatalf("post-close recover(Background) err = %v, want context.Canceled", err)
		}
		canceled, cancel := context.WithCancel(context.Background())
		cancel()
		if err := s.recover(canceled, runtime); !errors.Is(err, context.Canceled) {
			t.Fatalf("post-close recover(canceled) err = %v, want context.Canceled", err)
		}
		if _, _, err := cursor.Next(canceled); !errors.Is(err, context.Canceled) {
			t.Fatalf("post-close unwinding cursor.Next(canceled) err = %v, want context.Canceled", err)
		}
		if replacements.Load() != 0 {
			t.Fatalf("post-close recovery spawned %d replacements, want 0", replacements.Load())
		}
	})

	t.Run("parent_context_cancel_prevents_recovery", func(t *testing.T) {
		f := newFixture(t)
		runtime, wire := f.connect()
		parentCtx, parentCancel := context.WithCancel(t.Context())
		var replacements atomic.Int32
		s, err := New(parentCtx, runtime, func(context.Context, *receiversession.Runtime) (*receiversession.Runtime, error) {
			replacements.Add(1)
			next, _ := f.connect()
			return next, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()

		_ = wire.Close()
		<-runtime.Done()
		parentCancel()

		if err := s.recover(context.Background(), runtime); !errors.Is(err, context.Canceled) {
			t.Fatalf("parent-canceled recover err = %v, want context.Canceled", err)
		}
		if replacements.Load() != 0 {
			t.Fatalf("parent-canceled recovery spawned %d replacements, want 0", replacements.Load())
		}
	})

	t.Run("canceled_caller_does_not_spawn_or_poison_live_session", func(t *testing.T) {
		f := newFixture(t)
		runtime, wire := f.connect()
		var replacements atomic.Int32
		s, err := New(t.Context(), runtime, func(context.Context, *receiversession.Runtime) (*receiversession.Runtime, error) {
			replacements.Add(1)
			next, _ := f.connect()
			return next, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()

		_ = wire.Close()
		<-runtime.Done()

		canceled, cancel := context.WithCancel(t.Context())
		cancel()
		if err := s.recover(canceled, runtime); !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled caller recover err = %v, want context.Canceled", err)
		}
		if replacements.Load() != 0 {
			t.Fatalf("canceled caller spawned %d replacements, want 0", replacements.Load())
		}

		// Live session callers must still recover cleanly afterward.
		if err := s.recover(t.Context(), runtime); err != nil {
			t.Fatalf("live caller recover after canceled caller failed: %v", err)
		}
		if replacements.Load() != 1 {
			t.Fatalf("live caller replacements = %d, want 1", replacements.Load())
		}
	})

	t.Run("concurrent_close_and_recover_never_runs_replace_after_close_returns", func(t *testing.T) {
		f := newFixture(t)
		for range 16 {
			runtime, wire := f.connect()
			_ = wire.Close()
			<-runtime.Done()

			var closeReturned atomic.Bool
			var postCloseViolation atomic.Bool
			var replaceActive atomic.Int32
			s, err := New(t.Context(), runtime, func(ctx context.Context, _ *receiversession.Runtime) (*receiversession.Runtime, error) {
				replaceActive.Add(1)
				defer replaceActive.Add(-1)
				if closeReturned.Load() {
					postCloseViolation.Store(true)
				}
				<-ctx.Done()
				if closeReturned.Load() {
					postCloseViolation.Store(true)
				}
				return nil, ctx.Err()
			})
			if err != nil {
				t.Fatal(err)
			}

			canceled, cancel := context.WithCancel(t.Context())
			cancel()
			start := make(chan struct{})
			var wg sync.WaitGroup
			for i := range 6 {
				callerCtx := context.Background()
				if i%2 == 1 {
					callerCtx = canceled
				}
				wg.Go(func() {
					<-start
					_ = s.recover(callerCtx, runtime)
				})
			}
			wg.Go(func() {
				<-start
				s.Close()
				closeReturned.Store(true)
			})
			close(start)
			wg.Wait()

			if postCloseViolation.Load() || replaceActive.Load() != 0 {
				t.Fatalf("replace ran after Close returned: violation=%v active=%d", postCloseViolation.Load(), replaceActive.Load())
			}
		}
	})
}

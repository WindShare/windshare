package content

import (
	"context"
	"errors"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/windshare/windshare/core/catalog"
)

type testClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *testClock) Advance(duration time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(duration)
	c.mu.Unlock()
}

type testCatalog struct {
	records map[catalog.NodeID]catalog.NodeRecord
}

func (c testCatalog) Node(_ context.Context, id catalog.NodeID) (catalog.NodeRecord, bool, error) {
	record, exists := c.records[id]
	return record, exists, nil
}

type testStableFile struct {
	data     []byte
	drifted  atomic.Bool
	closed   atomic.Int32
	modified catalog.ModifiedTime
}

func (f *testStableFile) ExactSize() uint64                  { return uint64(len(f.data)) }
func (f *testStableFile) ModifiedTime() catalog.ModifiedTime { return f.modified }
func (f *testStableFile) Verify(context.Context) error {
	if f.drifted.Load() {
		return ErrSourceDrift
	}
	return nil
}
func (f *testStableFile) ReadAt(_ context.Context, destination []byte, offset uint64) (int, error) {
	if offset >= uint64(len(f.data)) {
		return 0, io.EOF
	}
	count := copy(destination, f.data[offset:])
	if count != len(destination) {
		return count, io.EOF
	}
	return count, nil
}
func (f *testStableFile) Close() error { f.closed.Add(1); return nil }

type testRevisionSource struct {
	mu      sync.Mutex
	files   []*testStableFile
	calls   int
	started chan struct{}
	release chan struct{}
}

func (s *testRevisionSource) OpenStable(ctx context.Context, _ catalog.NodeRecord) (StableFile, error) {
	s.mu.Lock()
	index := s.calls
	s.calls++
	var file *testStableFile
	if index < len(s.files) {
		file = s.files[index]
	}
	started, release := s.started, s.release
	s.mu.Unlock()
	if started != nil && index == 0 {
		close(started)
	}
	if release != nil && index == 0 {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-release:
		}
	}
	if file == nil {
		return nil, errors.New("no test stable file")
	}
	return file, nil
}

func (s *testRevisionSource) Calls() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

type sequenceIDs struct {
	mu   sync.Mutex
	next byte
}

func (g *sequenceIDs) nextValue() byte {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.next++
	return g.next
}

func (g *sequenceIDs) NewLeaseID() (LeaseID, error) {
	return contentID[LeaseID](g.nextValue()), nil
}

type recordingInvalidator struct {
	mu        sync.Mutex
	revisions []FileRevision
	retired   []FileRevision
}

func (i *recordingInvalidator) InvalidateRevision(_ catalog.FileID, revision FileRevision) {
	i.mu.Lock()
	i.revisions = append(i.revisions, revision)
	i.mu.Unlock()
}

func (i *recordingInvalidator) RetireRevision(_ catalog.FileID, revision FileRevision) {
	i.mu.Lock()
	i.retired = append(i.retired, revision)
	i.mu.Unlock()
}

func (i *recordingInvalidator) snapshot() (invalidated, retired []FileRevision) {
	i.mu.Lock()
	defer i.mu.Unlock()
	return append([]FileRevision(nil), i.revisions...), append([]FileRevision(nil), i.retired...)
}

func generousSession(t *testing.T, store *RevisionStore, name string) *RevisionSession {
	t.Helper()
	return limitedSession(t, store, name, CapacityLimits{StableHandles: 100, ActiveLeases: 100})
}

func limitedSession(
	t *testing.T,
	store *RevisionStore,
	name string,
	limits CapacityLimits,
) *RevisionSession {
	t.Helper()
	session, err := store.RegisterSession(SessionConfig{
		SessionID: SessionID(name), Limits: limits,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return session
}

func attachTestCapacity(
	t *testing.T,
	config *RevisionStoreConfig,
	processLimits CapacityLimits,
	shareLimits CapacityLimits,
) *HandlePool {
	t.Helper()
	pool, err := NewHandlePool(HandlePoolConfig{
		Limits: processLimits, RetryAfter: DefaultCapacityRetryAfter,
	})
	if err != nil {
		t.Fatal(err)
	}
	config.HandlePool = pool
	config.ShareLimits = shareLimits
	t.Cleanup(func() { _ = pool.Close() })
	return pool
}

func fileRecord(t *testing.T, size uint64) (catalog.FileID, catalog.NodeRecord) {
	t.Helper()
	file := catalogID[catalog.FileID](9)
	parent := catalogID[catalog.DirectoryID](8)
	locator, _ := catalog.NewSourceReference([]byte("object:" + "file"))
	identity, _ := catalog.NewSourceIdentity([]byte("identity"))
	candidate, _ := catalog.NewVersionCandidate([]byte("candidate"))
	record, err := catalog.NewFileNodeRecord(file, parent, "file.bin", locator, identity, candidate, size, catalog.ModifiedTime{})
	if err != nil {
		t.Fatal(err)
	}
	return file, record
}

func newRevisionStore(t *testing.T, source RevisionSource, clock Clock, cache RevisionCache, file catalog.FileID, record catalog.NodeRecord) *RevisionStore {
	t.Helper()
	pool, err := NewHandlePool(HandlePoolConfig{
		Limits:     CapacityLimits{StableHandles: 100, ActiveLeases: 100},
		RetryAfter: DefaultCapacityRetryAfter,
	})
	if err != nil {
		t.Fatal(err)
	}
	store, err := NewRevisionStore(RevisionStoreConfig{
		ShareInstance: catalogID[catalog.ShareInstance](1), ChunkSize: catalog.MinChunkSize,
		Catalog: testCatalog{records: map[catalog.NodeID]catalog.NodeRecord{file.NodeID(): record}},
		Source:  source, ManualClock: clock,
		HandlePool:  pool,
		ShareLimits: CapacityLimits{StableHandles: 100, ActiveLeases: 100},
		LeaseIDs:    &sequenceIDs{}, Cache: cache,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = store.Close()
		_ = pool.Close()
	})
	return store
}

func TestRevisionStoreSingleflightsOpenAndCreatesIndependentLeases(t *testing.T) {
	clock := &testClock{now: time.Unix(100, 0)}
	file, record := fileRecord(t, uint64(catalog.MinChunkSize)+1)
	data := append(make([]byte, catalog.MinChunkSize), 'i')
	stable := &testStableFile{data: data}
	reopened := &testStableFile{data: append([]byte(nil), data...)}
	source := &testRevisionSource{files: []*testStableFile{stable, reopened}, started: make(chan struct{}), release: make(chan struct{})}
	store := newRevisionStore(t, source, clock, nil, file, record)
	session := generousSession(t, store, "session")

	results := make(chan RevisionLease, 2)
	errorsOut := make(chan error, 2)
	for range 2 {
		go func() {
			lease, err := store.OpenRevision(context.Background(), file, session)
			results <- lease
			errorsOut <- err
		}()
	}
	<-source.started
	close(source.release)
	first, second := <-results, <-results
	if err := <-errorsOut; err != nil {
		t.Fatal(err)
	}
	if err := <-errorsOut; err != nil {
		t.Fatal(err)
	}
	if source.Calls() != 1 || first.Descriptor().FileRevision() != second.Descriptor().FileRevision() || first.ID() == second.ID() {
		t.Fatalf("open result: calls=%d first=%+v second=%+v", source.Calls(), first, second)
	}
	if first.Descriptor().BlockCountFieldPresent() {
		t.Fatal("revision descriptor exposed a derived block count")
	}
	if first.TTL() != LeaseTTL || first.RenewAfter() != LeaseTTL-LeaseRenewWindow {
		t.Fatalf("relative lease = ttl %v renew after %v", first.TTL(), first.RenewAfter())
	}

	ref, _ := NewBlockRef(file, first.Descriptor().FileRevision(), 1, first.Descriptor().Geometry())
	data, err := store.ReadBlock(context.Background(), second.ID(), ref)
	if err != nil || string(data) != "i" {
		t.Fatalf("tail block = %q, %v", data, err)
	}
	if _, err := store.RenewLease(second.ID()); !errors.Is(err, ErrRenewTooEarly) {
		t.Fatalf("early renew error = %v", err)
	}
	clock.Advance(LeaseRenewWindow + time.Second)
	renewed, err := store.RenewLease(second.ID())
	if err != nil || renewed.TTL() != LeaseTTL || renewed.RenewAfter() != LeaseTTL-LeaseRenewWindow {
		t.Fatalf("renewed lease = %+v, %v", renewed, err)
	}
	if err := store.EndLease(first.ID(), LeaseRelinquished); err != nil {
		t.Fatal(err)
	}
	if err := store.EndLease(first.ID(), LeaseRelinquished); err != nil {
		t.Fatal("release must be idempotent")
	}
	if err := store.EndLease(second.ID(), LeaseRelinquished); err != nil {
		t.Fatal(err)
	}
	third, err := store.OpenRevision(context.Background(), file, session)
	if err != nil || third.ID().IsZero() || third.ID() == second.ID() ||
		third.Descriptor().FileRevision() == second.Descriptor().FileRevision() || source.Calls() != 2 {
		t.Fatalf("post-relinquishment reopen = %+v, %v, calls=%d", third, err, source.Calls())
	}
	if stable.closed.Load() != 1 {
		t.Fatalf("stable source closes = %d", stable.closed.Load())
	}
	if err := store.EndLease(third.ID(), LeaseRelinquished); err != nil {
		t.Fatal(err)
	}
	if err := session.Close(); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	if store.CapacitySnapshot().Process().Used() != (CapacityUsage{}) ||
		store.CapacitySnapshot().Share().Used() != (CapacityUsage{}) ||
		session.Snapshot().Used() != (CapacityUsage{}) {
		t.Fatal("capacity leaked after store close")
	}
}

func TestSharedRevisionChargesStableHandleToCurrentLeaseSessions(t *testing.T) {
	clock := &testClock{now: time.Unix(100, 0)}
	file, record := fileRecord(t, 1)
	stable := &testStableFile{data: []byte{1}}
	store := newRevisionStore(t, &testRevisionSource{files: []*testStableFile{stable}}, clock, nil, file, record)
	sessionA := generousSession(t, store, "session-a")
	sessionB := generousSession(t, store, "session-b")

	first, err := store.OpenRevision(context.Background(), file, sessionA)
	if err != nil {
		t.Fatal(err)
	}
	second, err := store.OpenRevision(context.Background(), file, sessionA)
	if err != nil {
		t.Fatal(err)
	}
	third, err := store.OpenRevision(context.Background(), file, sessionB)
	if err != nil {
		t.Fatal(err)
	}
	if got := store.CapacitySnapshot().Process().Used(); got != (CapacityUsage{StableHandles: 1, ActiveLeases: 3}) {
		t.Fatalf("process capacity counted a shared handle per session: %+v", got)
	}
	if got := store.CapacitySnapshot().Share().Used(); got != (CapacityUsage{StableHandles: 1, ActiveLeases: 3}) {
		t.Fatalf("share capacity counted a shared handle per session: %+v", got)
	}
	if got := sessionA.Snapshot().Used(); got != (CapacityUsage{StableHandles: 1, ActiveLeases: 2}) {
		t.Fatalf("session A capacity = %+v", got)
	}
	if got := sessionB.Snapshot().Used(); got != (CapacityUsage{StableHandles: 1, ActiveLeases: 1}) {
		t.Fatalf("session B capacity = %+v", got)
	}

	_ = store.EndLease(first.ID(), LeaseRelinquished)
	if got := sessionA.Snapshot().Used(); got != (CapacityUsage{StableHandles: 1, ActiveLeases: 1}) {
		t.Fatalf("session A released its handle before its last lease: %+v", got)
	}
	_ = store.EndLease(second.ID(), LeaseRelinquished)
	if got := sessionA.Snapshot().Used(); got != (CapacityUsage{}) {
		t.Fatalf("session A retained a shared handle after its last lease: %+v", got)
	}
	if got := sessionB.Snapshot().Used(); got != (CapacityUsage{StableHandles: 1, ActiveLeases: 1}) {
		t.Fatalf("session A release changed session B accounting: %+v", got)
	}
	_ = store.EndLease(third.ID(), LeaseRelinquished)
	if got := sessionB.Snapshot().Used(); got != (CapacityUsage{}) {
		t.Fatalf("session B retained a handle after its last lease: %+v", got)
	}
	if got := store.CapacitySnapshot().Process().Used(); got != (CapacityUsage{}) {
		t.Fatalf("final relinquishment retained physical capacity: %+v", got)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestValidateLeaseGuardsCachedDeliveryAcrossIdentityExpiryAndClose(t *testing.T) {
	clock := &testClock{now: time.Unix(100, 0)}
	file, record := fileRecord(t, 1)
	stable := &testStableFile{data: []byte{1}}
	store := newRevisionStore(t, &testRevisionSource{files: []*testStableFile{stable}}, clock, nil, file, record)
	session := generousSession(t, store, "session")
	lease, err := store.OpenRevision(context.Background(), file, session)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.ValidateLease(lease.ID(), lease.Descriptor()); err != nil {
		t.Fatalf("active lease validation failed: %v", err)
	}
	if err := store.ValidateLease(LeaseID{}, lease.Descriptor()); !errors.Is(err, ErrInvalidLease) {
		t.Fatalf("zero lease validation error=%v", err)
	}
	otherRevision := catalogID[FileRevision](99)
	wrongDescriptor, err := NewFileRevisionDescriptor(
		lease.Descriptor().ShareInstance(), file, otherRevision,
		lease.Descriptor().Geometry(), lease.Descriptor().ModifiedTime(),
	)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.ValidateLease(lease.ID(), wrongDescriptor); !errors.Is(err, ErrInvalidLease) {
		t.Fatalf("cross-revision lease validation error=%v", err)
	}
	clock.Advance(LeaseTTL)
	if err := store.ValidateLease(lease.ID(), lease.Descriptor()); !errors.Is(err, ErrLeaseExpired) {
		t.Fatalf("expired lease validation error=%v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	if err := store.ValidateLease(lease.ID(), lease.Descriptor()); !errors.Is(err, ErrRevisionStoreClosed) {
		t.Fatalf("closed store validation error=%v", err)
	}
}

func TestRevisionDriftInvalidatesEveryLeaseAndCache(t *testing.T) {
	clock := &testClock{now: time.Unix(100, 0)}
	file, record := fileRecord(t, uint64(catalog.MinChunkSize))
	stable := &testStableFile{data: make([]byte, catalog.MinChunkSize)}
	source := &testRevisionSource{files: []*testStableFile{stable}}
	invalidator := &recordingInvalidator{}
	store := newRevisionStore(t, source, clock, invalidator, file, record)
	session := generousSession(t, store, "session")
	first, err := store.OpenRevision(context.Background(), file, session)
	if err != nil {
		t.Fatal(err)
	}
	second, err := store.OpenRevision(context.Background(), file, session)
	if err != nil {
		t.Fatal(err)
	}
	stable.drifted.Store(true)
	ref, _ := NewBlockRef(file, first.Descriptor().FileRevision(), 0, first.Descriptor().Geometry())
	if _, err := store.ReadBlock(context.Background(), first.ID(), ref); !errors.Is(err, ErrRevisionDrift) {
		t.Fatalf("drift read error = %v", err)
	}
	if _, err := store.ReadBlock(context.Background(), second.ID(), ref); !errors.Is(err, ErrRevisionDrift) {
		t.Fatalf("sibling lease error = %v", err)
	}
	if stable.closed.Load() != 1 || len(invalidator.revisions) != 1 {
		t.Fatalf("drift cleanup: closes=%d invalidations=%d", stable.closed.Load(), len(invalidator.revisions))
	}
	if store.CapacitySnapshot().Process().Used() != (CapacityUsage{}) ||
		store.CapacitySnapshot().Share().Used() != (CapacityUsage{}) ||
		session.Snapshot().Used() != (CapacityUsage{}) {
		t.Fatal("drift leaked capacity")
	}
}

func TestOpenRevisionsPreservesOrderAndPerItemFailure(t *testing.T) {
	clock := &testClock{now: time.Unix(100, 0)}
	file, record := fileRecord(t, uint64(catalog.MinChunkSize))
	stable := &testStableFile{data: make([]byte, catalog.MinChunkSize)}
	store := newRevisionStore(t, &testRevisionSource{files: []*testStableFile{stable}}, clock, nil, file, record)
	session := generousSession(t, store, "session")
	missing := catalogID[catalog.FileID](77)
	results, err := store.OpenRevisions(context.Background(), []OpenRevisionRequest{{FileID: missing}, {FileID: file}}, session)
	if err != nil || len(results) != 2 || results[0].FileID != missing || results[0].Err == nil || results[1].FileID != file || results[1].Err != nil {
		t.Fatalf("batch result = %+v, %v", results, err)
	}
	tooMany := make([]OpenRevisionRequest, MaxOpenRevisionBatch+1)
	if _, err := store.OpenRevisions(context.Background(), tooMany, session); !errors.Is(err, ErrOpenBatchLimit) {
		t.Fatalf("batch limit error = %v", err)
	}
	manyRanges := make([]Range, MaxInitialRangesPerFile+1)
	for index := range manyRanges {
		manyRanges[index] = Range{Offset: uint64(index * 2), End: uint64(index*2 + 1)}
	}
	rangeSet, err := NewRangeSet(manyRanges)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.OpenRevisions(context.Background(), []OpenRevisionRequest{{FileID: file, InitialRanges: rangeSet}}, session); !errors.Is(err, ErrInitialRangeLimit) {
		t.Fatalf("per-file initial-range limit = %v", err)
	}
	validRanges, err := NewRangeSet(manyRanges[:MaxInitialRangesPerFile])
	if err != nil {
		t.Fatal(err)
	}
	totalOverflow := make([]OpenRevisionRequest, MaxInitialRangesPerRequest/MaxInitialRangesPerFile+1)
	for index := range totalOverflow {
		totalOverflow[index] = OpenRevisionRequest{FileID: file, InitialRanges: validRanges}
	}
	if _, err := store.OpenRevisions(context.Background(), totalOverflow, session); !errors.Is(err, ErrInitialRangeLimit) {
		t.Fatalf("request initial-range limit = %v", err)
	}
}

func TestRevisionReadBlockIntoMatchesReadBlockAndValidatesLength(t *testing.T) {
	payload := make([]byte, catalog.MinChunkSize+37)
	for i := range payload {
		payload[i] = byte(i*17 + 3)
	}
	fileID, record := fileRecord(t, uint64(len(payload)))
	source := &testRevisionSource{files: []*testStableFile{{data: payload}}}
	clock := &testClock{now: time.Unix(1_700_000_000, 0)}
	store := newRevisionStore(t, source, clock, nil, fileID, record)
	session := limitedSession(t, store, "session-read-into", CapacityLimits{StableHandles: 100, ActiveLeases: 100})

	results, err := session.OpenRevisions(t.Context(), []OpenRevisionRequest{{FileID: fileID}})
	if err != nil || len(results) != 1 || results[0].Err != nil {
		t.Fatalf("open revisions: %+v, err=%v", results, err)
	}
	lease := results[0].Lease
	ref0, err := NewBlockRef(fileID, lease.Descriptor().FileRevision(), 0, lease.Descriptor().Geometry())
	if err != nil {
		t.Fatal(err)
	}
	ref1, err := NewBlockRef(fileID, lease.Descriptor().FileRevision(), 1, lease.Descriptor().Geometry())
	if err != nil {
		t.Fatal(err)
	}

	want0, err := session.ReadBlock(t.Context(), lease.ID(), ref0)
	if err != nil {
		t.Fatal(err)
	}
	got0 := make([]byte, len(want0))
	if err := session.ReadBlockInto(t.Context(), lease.ID(), ref0, got0); err != nil {
		t.Fatalf("ReadBlockInto(0): %v", err)
	}
	if string(got0) != string(want0) {
		t.Fatal("ReadBlockInto(0) bytes differ from ReadBlock(0)")
	}

	got1 := make([]byte, 37)
	if err := store.ReadBlockInto(t.Context(), lease.ID(), ref1, got1); err != nil {
		t.Fatalf("ReadBlockInto(1): %v", err)
	}
	if string(got1) != string(payload[catalog.MinChunkSize:]) {
		t.Fatal("ReadBlockInto(1) tail bytes differ from source")
	}

	if err := session.ReadBlockInto(t.Context(), lease.ID(), ref1, nil); !errors.Is(err, ErrInvalidBlockRef) {
		t.Fatalf("nil dst error = %v, want ErrInvalidBlockRef", err)
	}
	if err := session.ReadBlockInto(t.Context(), lease.ID(), ref1, make([]byte, 36)); !errors.Is(err, ErrInvalidBlockRef) {
		t.Fatalf("short dst error = %v, want ErrInvalidBlockRef", err)
	}
	if err := session.ReadBlockInto(t.Context(), lease.ID(), ref1, make([]byte, 38)); !errors.Is(err, ErrInvalidBlockRef) {
		t.Fatalf("long dst error = %v, want ErrInvalidBlockRef", err)
	}
}

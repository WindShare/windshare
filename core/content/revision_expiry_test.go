package content

import (
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/windshare/windshare/core/catalog"
)

type observedManualClock struct {
	testClock
	reads atomic.Int64
}

func (c *observedManualClock) Now() time.Time {
	c.reads.Add(1)
	return c.testClock.Now()
}

func TestRevisionExpiryReadsManualClockOnlyOnDemand(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		clock := &observedManualClock{testClock: testClock{now: time.Unix(100, 0)}}
		file, record := fileRecord(t, 1)
		stable := &testStableFile{data: []byte{1}}
		store := newRevisionStore(t, &testRevisionSource{files: []*testStableFile{stable}}, clock, nil, file, record)
		session := generousSession(t, store, "manual")
		lease, err := session.OpenRevision(t.Context(), file)
		if err != nil {
			t.Fatal(err)
		}

		// Runtime timers can advance while the store clock is paused just before expiry.
		const remaining = time.Millisecond
		clock.Advance(LeaseTTL - remaining)
		before := clock.reads.Load()
		synctest.Sleep(LeaseTTL + remaining)
		if reads := clock.reads.Load() - before; reads != 0 {
			t.Fatalf("background reads of paused clock = %d", reads)
		}

		clock.Advance(remaining)
		if err := session.ValidateLease(lease.ID(), lease.Descriptor()); !errors.Is(err, ErrLeaseExpired) {
			t.Fatalf("validation at lease expiry = %v", err)
		}
		clock.Advance(RevisionResumeGrace)
		synctest.Sleep(RevisionResumeGrace)
		if stable.closed.Load() != 0 {
			t.Fatal("runtime timer retired a manually timed revision")
		}
		if err := session.ValidateLease(lease.ID(), lease.Descriptor()); !errors.Is(err, ErrLeaseExpired) {
			t.Fatalf("validation after grace = %v", err)
		}
		if stable.closed.Load() != 1 || store.pool.Snapshot().Used() != (CapacityUsage{}) {
			t.Fatal("on-demand expiry did not release the idle file and capacity")
		}
	})
}

func TestRevisionExpirySettlesUnrenewedLeaseThenGraceWithoutTraffic(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		file, record := fileRecord(t, 1)
		stable := &testStableFile{data: []byte{1}}
		cache := &recordingInvalidator{}
		store := newRevisionStore(t, &testRevisionSource{files: []*testStableFile{stable}}, nil, cache, file, record)
		session := generousSession(t, store, "inactive")
		lease, err := session.OpenRevision(t.Context(), file)
		if err != nil {
			t.Fatal(err)
		}
		synctest.Sleep(LeaseTTL)
		if used := session.Snapshot().Used(); used != (CapacityUsage{}) {
			t.Fatalf("expired lease still charged to session: %+v", used)
		}
		if used := store.pool.Snapshot().Used(); used != (CapacityUsage{StableHandles: 1}) || stable.closed.Load() != 0 {
			t.Fatalf("capacity during grace = %+v, closes = %d", used, stable.closed.Load())
		}
		synctest.Sleep(RevisionResumeGrace)
		if used := store.pool.Snapshot().Used(); used != (CapacityUsage{}) || stable.closed.Load() != 1 {
			t.Fatalf("capacity after grace = %+v, closes = %d", used, stable.closed.Load())
		}
		if invalid, retired := cache.snapshot(); len(invalid) != 0 || len(retired) != 1 || retired[0] != lease.Descriptor().FileRevision() {
			t.Fatalf("cache invalidations = %v, retirements = %v", invalid, retired)
		}
	})
}

func TestRevisionExpiryRespectsReconnectAndRenewal(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		file, record := fileRecord(t, 1)
		stable := &testStableFile{data: []byte{1}}
		store := newRevisionStore(t, &testRevisionSource{files: []*testStableFile{stable}}, nil, nil, file, record)
		first := generousSession(t, store, "first")
		second := generousSession(t, store, "second")
		lease, err := first.OpenRevision(t.Context(), file)
		if err != nil {
			t.Fatal(err)
		}
		if err := first.EndLease(lease.ID(), LeaseDetached); err != nil {
			t.Fatal(err)
		}
		synctest.Sleep(RevisionResumeGrace - time.Second)
		resumed, err := second.OpenRevision(t.Context(), file)
		if err != nil || resumed.Descriptor() != lease.Descriptor() {
			t.Fatalf("resume during grace = %+v, %v", resumed, err)
		}
		synctest.Sleep(LeaseTTL - LeaseRenewWindow)
		if _, err := second.RenewLease(resumed.ID()); err != nil {
			t.Fatal(err)
		}
		synctest.Sleep(LeaseTTL - time.Second)
		if used := second.Snapshot().Used(); used.ActiveLeases != 1 || stable.closed.Load() != 0 {
			t.Fatalf("renewal lost to an earlier deadline: %+v, closes = %d", used, stable.closed.Load())
		}
		synctest.Sleep(time.Second + RevisionResumeGrace)
		if stable.closed.Load() != 1 {
			t.Fatalf("closes after renewed lease and grace = %d", stable.closed.Load())
		}
	})
}

func TestRevisionExpiryAdvancesAcrossIdleAndActiveFiles(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		idleID, idleRecord := capacityRecord(t, 1)
		activeID, activeRecord := capacityRecord(t, 2)
		idle, active := &testStableFile{data: []byte{1}}, &testStableFile{data: []byte{2}}
		limits := CapacityLimits{StableHandles: 2, ActiveLeases: 2}
		pool := newCapacityTestPool(t, limits, nil)
		store := newCapacityTestStore(t, pool, 1, limits, nil,
			map[catalog.NodeID]catalog.NodeRecord{idleID.NodeID(): idleRecord, activeID.NodeID(): activeRecord},
			&mappedRevisionSource{
				files: map[catalog.FileID]StableFile{idleID: idle, activeID: active}, calls: make(map[catalog.FileID]int),
			})
		session := capacitySession(t, store, "shared", limits)
		lease, err := session.OpenRevision(t.Context(), idleID)
		if err != nil {
			t.Fatal(err)
		}
		if err := session.EndLease(lease.ID(), LeaseDetached); err != nil {
			t.Fatal(err)
		}
		synctest.Sleep(RevisionResumeGrace - time.Second)
		if _, err := session.OpenRevision(t.Context(), activeID); err != nil {
			t.Fatal(err)
		}
		synctest.Sleep(time.Second)
		if idle.closed.Load() != 1 || active.closed.Load() != 0 || session.Snapshot().Used().ActiveLeases != 1 {
			t.Fatalf("earliest deadline: idle closes = %d, active closes = %d", idle.closed.Load(), active.closed.Load())
		}
		synctest.Sleep(LeaseTTL - time.Second)
		if used := pool.Snapshot().Used(); used != (CapacityUsage{StableHandles: 1}) {
			t.Fatalf("next lease expiry: %+v", used)
		}
		synctest.Sleep(RevisionResumeGrace)
		if active.closed.Load() != 1 || pool.Snapshot().Used() != (CapacityUsage{}) {
			t.Fatalf("last grace expiry: closes = %d, capacity = %+v", active.closed.Load(), pool.Snapshot().Used())
		}
	})
}

func openExpiringFile(t *testing.T, stable *capacityStableFile) (*RevisionStore, RevisionLease, *recordingInvalidator) {
	t.Helper()
	file, record := capacityRecord(t, 1)
	cache := &recordingInvalidator{}
	store := newRevisionStore(t, &mappedRevisionSource{
		files: map[catalog.FileID]StableFile{file: stable}, calls: make(map[catalog.FileID]int),
	}, nil, cache, file, record)
	lease, err := generousSession(t, store, "reader").OpenRevision(t.Context(), file)
	if err != nil {
		t.Fatal(err)
	}
	return store, lease, cache
}

func TestRevisionExpiryDefersPhysicalCloseUntilLastReader(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stable := &capacityStableFile{data: []byte{1}, readStarted: make(chan struct{}), readRelease: make(chan struct{})}
		store, lease, cache := openExpiringFile(t, stable)
		desc := lease.Descriptor()
		ref, err := NewBlockRef(desc.FileID(), desc.FileRevision(), 0, desc.Geometry())
		if err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() {
			_, err := store.ReadBlock(t.Context(), lease.ID(), ref)
			done <- err
		}()
		<-stable.readStarted
		if err := store.EndLease(lease.ID(), LeaseDetached); err != nil {
			t.Error(err)
		}
		synctest.Sleep(RevisionResumeGrace)
		if _, retired := cache.snapshot(); len(retired) != 1 || stable.closed.Load() != 0 {
			t.Errorf("during read: retirements = %v, closes = %d", retired, stable.closed.Load())
		}
		close(stable.readRelease)
		if err := <-done; err != nil || stable.closeDuringRead.Load() || stable.closed.Load() != 1 {
			t.Fatalf("read = %v, premature close = %v, closes = %d", err, stable.closeDuringRead.Load(), stable.closed.Load())
		}
	})
}

func TestRevisionExpiryJoinsStoreClose(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stable := &capacityStableFile{data: []byte{1}, closeStarted: make(chan struct{}), closeRelease: make(chan struct{})}
		store, lease, cache := openExpiringFile(t, stable)
		if err := store.EndLease(lease.ID(), LeaseDetached); err != nil {
			close(stable.closeRelease)
			t.Fatal(err)
		}
		synctest.Sleep(RevisionResumeGrace)
		select {
		case <-stable.closeStarted:
		default:
			close(stable.closeRelease)
			t.Fatal("idle expiry did not start closing the file")
		}
		done := make(chan error, 1)
		go func() { done <- store.Close() }()
		synctest.Wait()
		if !store.CapacitySnapshot().Closed() || len(done) != 0 {
			t.Error("store shutdown did not wait for the in-flight file close")
		}
		close(stable.closeRelease)
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		if _, retired := cache.snapshot(); len(retired) != 1 || stable.closed.Load() != 1 || store.pool.Snapshot().Used() != (CapacityUsage{}) {
			t.Fatalf("shutdown left expiry unsettled: retirements = %v, closes = %d", retired, stable.closed.Load())
		}
	})
}

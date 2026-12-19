package transfer

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"testing/synctest"

	"github.com/windshare/windshare/core/capacityledger"
	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/content"
	"github.com/windshare/windshare/core/content/records"
	"github.com/windshare/windshare/core/transfer/lanes"
)

func TestBrokerCloseJoinsOutputBeforeAuditingDeliveredBytes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		descriptor := transferDescriptor(t, 1)
		lane := &countingLane{records: map[uint64]records.BlockRecord{0: transferRecord(t, descriptor, 0)}}
		limit := uint64(catalog.MinChunkSize) * 3
		broker, lanes, _, lease, budget := newBrokerFixture(t, 1, lane, limit, limit)
		defer lanes.Close()
		writing, resume := make(chan struct{}), make(chan struct{})
		readDone, closeDone := make(chan error, 1), make(chan error, 1)
		sinkCanceled := false
		go func() {
			readDone <- broker.ReadRange(context.Background(), lease, descriptor, content.Range{End: descriptor.ExactSize()},
				RangeSinkFunc(func(ctx context.Context, _ uint64, _ content.Plaintext) error {
					close(writing)
					<-resume
					sinkCanceled = errors.Is(ctx.Err(), context.Canceled)
					return ctx.Err()
				}))
		}()
		<-writing
		go func() { closeDone <- broker.Close() }()
		synctest.Wait()
		select {
		case err := <-closeDone:
			t.Fatalf("close audited an active output: %v", err)
		default:
		}
		if budget.Used() == 0 {
			t.Fatal("shutdown revoked a buffer still used by output")
		}
		close(resume)
		if err := <-readDone; !errors.Is(err, ErrBrokerClosed) || !sinkCanceled {
			t.Fatalf("read shutdown: %v, sinkCanceled=%v", err, sinkCanceled)
		}
		if err := <-closeDone; err != nil {
			t.Fatal(err)
		}
		if err := budget.Close(); err != nil {
			t.Fatal(err)
		}
	})
}

func TestBrokerCloseReportsAnUnreturnedReservation(t *testing.T) {
	broker := newBrokerCacheFixture(t, 8)
	held, ok := broker.account.Reserve(2)
	if !ok {
		t.Fatal("reservation failed")
	}
	var retained *capacityledger.UnreleasedError
	if err := broker.Close(); !errors.As(err, &retained) || retained.Used != 2 {
		t.Fatalf("close lost outstanding ownership: %v", err)
	}
	if broker.UsedBytes() != 2 {
		t.Fatal("close erased leaked accounting")
	}
	held.Release()
	if err := broker.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestBlockBrokerGetBlockIsIndependentOnMissAndHit(t *testing.T) {
	descriptor := transferDescriptor(t, 1)
	expected := transferRecord(t, descriptor, 0)
	want := expected.Data()
	lane := &countingLane{records: map[uint64]records.BlockRecord{0: expected}}
	limit := uint64(catalog.MinChunkSize) * 4
	broker, lanes, _, lease, budget := newBrokerFixture(t, 1, lane, limit, limit)
	t.Cleanup(func() { closeBrokerFixture(t, broker, lanes, budget) })

	for range 2 {
		got, err := broker.GetBlock(t.Context(), lease, descriptor, 0)
		if err != nil {
			t.Fatalf("GetBlock: %v", err)
		}
		if !bytes.Equal(got, want) {
			t.Fatal("GetBlock returned unexpected bytes")
		}
		got[0] ^= 0xff
	}
	if len(lane.indices()) != 1 {
		t.Fatal("second GetBlock did not use the cached block")
	}

	var readOut []byte
	if err := broker.ReadRange(t.Context(), lease, descriptor, content.Range{End: descriptor.ExactSize()},
		RangeSinkFunc(func(_ context.Context, _ uint64, data content.Plaintext) error {
			readOut = data.Clone()
			return nil
		})); err != nil {
		t.Fatalf("ReadRange: %v", err)
	}
	if !bytes.Equal(readOut, want) {
		t.Fatal("mutating GetBlock result corrupted subsequent ReadRange")
	}
}

func TestBlockBrokerConcurrentInflightGetBlockAndPartialReadRangeOwnership(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		descriptor := transferDescriptor(t, 1)
		expected := transferRecord(t, descriptor, 0)
		want := expected.Data()
		started := make(chan struct{})
		release := make(chan struct{})
		lane := &countingLane{
			records: map[uint64]records.BlockRecord{0: expected},
			started: started,
			release: release,
		}
		limit := uint64(catalog.MinChunkSize) * 4
		broker, lanes, _, lease, budget := newBrokerFixture(t, 1, lane, limit, limit)
		t.Cleanup(func() { closeBrokerFixture(t, broker, lanes, budget) })

		partial := content.Range{Offset: 17, End: 129}
		// Keep the view live until the competing caller changes its copy.
		// Comparing a snapshot made before the change would hide aliasing.
		mutated := make(chan struct{})
		var partialOut []byte
		readDone := make(chan error, 1)
		go func() {
			readDone <- broker.ReadRange(context.Background(), lease, descriptor, partial,
				RangeSinkFunc(func(_ context.Context, _ uint64, data content.Plaintext) error {
					<-mutated
					partialOut = data.Clone()
					return nil
				}))
		}()

		<-started
		type blockResult struct {
			data []byte
			err  error
		}
		getDone := make(chan blockResult, 1)
		go func() {
			data, err := broker.GetBlock(context.Background(), lease, descriptor, 0)
			getDone <- blockResult{data: data, err: err}
		}()

		synctest.Wait()
		close(release)

		got := <-getDone
		if got.err != nil {
			t.Errorf("concurrent GetBlock: %v", got.err)
		} else if !bytes.Equal(got.data, want) {
			t.Error("concurrent GetBlock returned unexpected bytes")
		} else {
			got.data[0] ^= 0xff
			got.data[partial.Offset] ^= 0xff
		}
		close(mutated)
		if err := <-readDone; err != nil {
			t.Fatalf("cache-miss ReadRange: %v", err)
		}
		if len(lane.indices()) != 1 {
			t.Fatalf("expected single shared inflight fetch, got %v", lane.indices())
		}
		if !bytes.Equal(partialOut, want[partial.Offset:partial.End]) {
			t.Fatal("GetBlock mutation changed a live range view")
		}

		var fullOut []byte
		if err := broker.ReadRange(context.Background(), lease, descriptor, content.Range{End: descriptor.ExactSize()},
			RangeSinkFunc(func(_ context.Context, _ uint64, data content.Plaintext) error {
				fullOut = data.Clone()
				return nil
			})); err != nil {
			t.Fatalf("post-mutation ReadRange: %v", err)
		}
		if !bytes.Equal(fullOut, want) {
			t.Fatal("GetBlock mutation corrupted cached block")
		}
	})
}

// A fetch can succeed before the winning lane has released its reservation.
// Match receiver shutdown so the budget audit observes physical settlement.
func closeBrokerFixture(t *testing.T, broker *BlockBroker, set *lanes.Set, budget *PlaintextBudget) {
	t.Helper()
	broker.Stop()
	set.Close()
	if err := broker.Close(); err != nil {
		t.Error(err)
	}
	if err := budget.Close(); err != nil {
		t.Error(err)
	}
}

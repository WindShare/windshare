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
				RangeSinkFunc(func(ctx context.Context, _ uint64, _ []byte) error {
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

func TestBlockBrokerGetBlockOwnsSliceWhileReadRangeSharesImmutableCallData(t *testing.T) {
	descriptor := transferDescriptor(t, 1)
	expected := transferRecord(t, descriptor, 0)
	want := expected.Data()
	lane := &countingLane{records: map[uint64]records.BlockRecord{0: expected}}
	limit := uint64(catalog.MinChunkSize) * 4
	broker, lanes, _, lease, budget := newBrokerFixture(t, 1, lane, limit, limit)
	defer lanes.Close()

	got, err := broker.GetBlock(t.Context(), lease, descriptor, 0)
	if err != nil {
		t.Fatalf("GetBlock: %v", err)
	}
	if string(got) != string(want) {
		t.Fatal("GetBlock returned unexpected bytes")
	}
	// Mutating the slice returned by GetBlock must not corrupt cached bytes.
	got[0] ^= 0xff

	var readOut []byte
	if err := broker.ReadRange(t.Context(), lease, descriptor, content.Range{End: descriptor.ExactSize()},
		RangeSinkFunc(func(_ context.Context, _ uint64, data []byte) error {
			readOut = append(readOut, data...)
			return nil
		})); err != nil {
		t.Fatalf("ReadRange: %v", err)
	}
	if string(readOut) != string(want) {
		t.Fatal("mutating GetBlock result corrupted subsequent ReadRange")
	}
	if err := broker.Close(); err != nil {
		t.Fatal(err)
	}
	if err := budget.Close(); err != nil {
		t.Fatal(err)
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
		defer lanes.Close()

		partial := content.Range{Offset: 17, End: 129}
		var partialOut []byte
		var sinkCap int
		var sinkLen int
		readDone := make(chan error, 1)
		go func() {
			readDone <- broker.ReadRange(context.Background(), lease, descriptor, partial,
				RangeSinkFunc(func(_ context.Context, _ uint64, data []byte) error {
					sinkLen = len(data)
					sinkCap = cap(data)
					partialOut = append(partialOut, data...)
					// Appending to the partial slice must not overwrite cached bytes past End.
					_ = append(data, 0xaa, 0xbb)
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

		if err := <-readDone; err != nil {
			t.Fatalf("cache-miss ReadRange: %v", err)
		}
		got := <-getDone
		if got.err != nil {
			t.Fatalf("concurrent GetBlock: %v", got.err)
		}
		if len(lane.indices()) != 1 {
			t.Fatalf("expected single shared inflight fetch, got %v", lane.indices())
		}
		if sinkCap != sinkLen {
			t.Fatalf("partial WriteRange cap=%d, want len=%d", sinkCap, sinkLen)
		}
		if !bytes.Equal(partialOut, want[partial.Offset:partial.End]) {
			t.Fatal("cache-miss ReadRange returned unexpected bytes")
		}
		if !bytes.Equal(got.data, want) {
			t.Fatal("concurrent GetBlock returned unexpected bytes")
		}

		// Mutating GetBlock's owned slice must not affect ReadRange or the cache.
		got.data[0] ^= 0xff
		got.data[partial.Offset] ^= 0xff
		if !bytes.Equal(partialOut, want[partial.Offset:partial.End]) {
			t.Fatal("GetBlock mutation aliased ReadRange output")
		}

		var fullOut []byte
		if err := broker.ReadRange(context.Background(), lease, descriptor, content.Range{End: descriptor.ExactSize()},
			RangeSinkFunc(func(_ context.Context, _ uint64, data []byte) error {
				fullOut = append(fullOut, data...)
				return nil
			})); err != nil {
			t.Fatalf("post-mutation ReadRange: %v", err)
		}
		if !bytes.Equal(fullOut, want) {
			t.Fatal("GetBlock mutation or partial append corrupted cached block")
		}
		if err := broker.Close(); err != nil {
			t.Fatal(err)
		}
		if err := budget.Close(); err != nil {
			t.Fatal(err)
		}
	})
}

package transfer

import (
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

package transfer

import (
	"context"
	"errors"
	"testing"

	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/content"
	"github.com/windshare/windshare/core/content/records"
	transferlanes "github.com/windshare/windshare/core/transfer/lanes"
)

func TestBlockBrokerReadRangeRejectsForeignSelectionBeforeFetching(t *testing.T) {
	fetched := false
	broker, lanes, descriptor, lease, _ := newBrokerFixture(
		t,
		1,
		laneFunction(func(context.Context, transferlanes.Demand) (records.BlockRecord, error) {
			fetched = true
			return records.BlockRecord{}, nil
		}),
		uint64(catalog.MinChunkSize)*3,
		uint64(catalog.MinChunkSize)*3,
	)
	defer broker.Close()
	defer lanes.Close()

	foreign, err := content.NewFileRevisionDescriptor(
		transferID[catalog.ShareInstance](77),
		descriptor.FileID(),
		descriptor.FileRevision(),
		descriptor.Geometry(),
		descriptor.ModifiedTime(),
	)
	if err != nil {
		t.Fatal(err)
	}
	err = broker.ReadRange(
		context.Background(),
		lease,
		foreign,
		content.Range{Offset: 0, End: 1},
		RangeSinkFunc(func(context.Context, uint64, content.Plaintext) error { return nil }),
	)
	if !errors.Is(err, ErrInvalidDemand) || fetched {
		t.Fatalf("foreign selection read = %v, fetched = %v", err, fetched)
	}
}

func TestBlockBrokerReadRangePreservesAsynchronousBlockFailure(t *testing.T) {
	want := errors.New("source block unavailable")
	broker, lanes, descriptor, lease, _ := newBrokerFixture(
		t,
		1,
		laneFunction(func(context.Context, transferlanes.Demand) (records.BlockRecord, error) {
			return records.BlockRecord{}, want
		}),
		uint64(catalog.MinChunkSize)*3,
		uint64(catalog.MinChunkSize)*3,
	)
	defer broker.Close()
	defer lanes.Close()

	sinkCalled := false
	err := broker.ReadRange(
		context.Background(),
		lease,
		descriptor,
		content.Range{Offset: 0, End: 1},
		RangeSinkFunc(func(context.Context, uint64, content.Plaintext) error {
			sinkCalled = true
			return nil
		}),
	)
	if !errors.Is(err, want) || sinkCalled {
		t.Fatalf("failed block read = %v, sink called = %v", err, sinkCalled)
	}
}

func TestBlockBrokerReadRangeRejectsAlreadyCancelledWork(t *testing.T) {
	broker, lanes, descriptor, lease, _ := newBrokerFixture(
		t,
		1,
		laneFunction(func(context.Context, transferlanes.Demand) (records.BlockRecord, error) {
			return records.BlockRecord{}, errors.New("cancelled read unexpectedly fetched content")
		}),
		uint64(catalog.MinChunkSize)*3,
		uint64(catalog.MinChunkSize)*3,
	)
	defer broker.Close()
	defer lanes.Close()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	sinkCalled := false
	err := broker.ReadRange(
		ctx,
		lease,
		descriptor,
		content.Range{Offset: 0, End: 1},
		RangeSinkFunc(func(context.Context, uint64, content.Plaintext) error {
			sinkCalled = true
			return nil
		}),
	)
	if !errors.Is(err, context.Canceled) || sinkCalled {
		t.Fatalf("cancelled range read = %v, sink called = %v", err, sinkCalled)
	}
}

func TestBlockBrokerReadRangeBrokerStopDuringSinkWriteReturnsErrBrokerClosed(t *testing.T) {
	descriptor := transferDescriptor(t, 2)
	broker, lanes, _, lease, _ := newBrokerFixture(
		t,
		2,
		laneFunction(func(_ context.Context, demand transferlanes.Demand) (records.BlockRecord, error) {
			return transferRecord(t, descriptor, demand.Index), nil
		}),
		uint64(catalog.MinChunkSize)*6,
		uint64(catalog.MinChunkSize)*6,
	)
	defer broker.Close()
	defer lanes.Close()

	requested := content.Range{Offset: 0, End: descriptor.ExactSize()}
	atomicSink, err := newAtomicRequestedRangeSink(requested, func(context.Context, uint64, []byte) error {
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	writes := 0
	intercept := RangeSinkFunc(func(ctx context.Context, offset uint64, data content.Plaintext) error {
		writes++
		if writes == 2 {
			broker.Stop()
			<-ctx.Done()
		}
		return atomicSink.WriteRange(ctx, offset, data)
	})
	err = broker.ReadRange(context.Background(), lease, descriptor, requested, intercept)
	if !errors.Is(err, ErrBrokerClosed) {
		t.Fatalf("broker stop during sink write = %v, want ErrBrokerClosed", err)
	}
	if contractErr := atomicSink.ContractFailure(); contractErr != nil {
		t.Fatalf("broker stop poisoned atomic sink contract failure = %v", contractErr)
	}
}

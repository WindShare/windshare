package transfer

import (
	"context"
	"errors"
	"math"
	"testing"
	"time"

	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/content"
	"github.com/windshare/windshare/core/content/records"
	"github.com/windshare/windshare/core/session/protocolsession"
	"github.com/windshare/windshare/core/transfer/fault"
	transferlanes "github.com/windshare/windshare/core/transfer/lanes"
)

type adversarialRangeReaderMode uint8

const (
	adversarialRangeExtraFuture adversarialRangeReaderMode = iota + 1
	adversarialRangeOutside
	adversarialRangeDuplicate
	adversarialRangePartial
	adversarialRangeErrorAfterWrite
	adversarialRangeSwallowedViolation
	adversarialRangeCanceledBeforeWrite
	adversarialRangeInternalCancelThenError
	adversarialRangeInternalCancelThenRetry
	adversarialRangeInternalCancelThenReopened
)

type adversarialRangeReader struct {
	mode   adversarialRangeReaderMode
	err    error
	cancel context.CancelFunc
}

func (reader adversarialRangeReader) ReadRange(
	ctx context.Context,
	_ RevisionHandle,
	descriptor content.FileRevisionDescriptor,
	requested content.Range,
	sink RangeSink,
) error {
	length := int(requested.Length())
	data := content.BorrowPlaintext(make([]byte, length))
	switch reader.mode {
	case adversarialRangeExtraFuture:
		if err := sink.WriteRange(ctx, requested.Offset, data); err != nil {
			return err
		}
		return sink.WriteRange(ctx, requested.End, content.BorrowPlaintext([]byte{1}))
	case adversarialRangeOutside:
		return sink.WriteRange(ctx, requested.End, content.BorrowPlaintext([]byte{1}))
	case adversarialRangeDuplicate:
		half := max(1, length/2)
		if err := sink.WriteRange(ctx, requested.Offset, data.Slice(0, half)); err != nil {
			return err
		}
		return sink.WriteRange(ctx, requested.Offset, data.Slice(0, half))
	case adversarialRangePartial:
		return sink.WriteRange(ctx, requested.Offset, data.Slice(0, max(1, length/2)))
	case adversarialRangeErrorAfterWrite:
		if err := sink.WriteRange(ctx, requested.Offset, data); err != nil {
			return err
		}
		return reader.err
	case adversarialRangeSwallowedViolation:
		if err := sink.WriteRange(ctx, requested.Offset, data); err != nil {
			return err
		}
		_ = sink.WriteRange(ctx, requested.End, content.BorrowPlaintext([]byte{1}))
		return reader.err
	case adversarialRangeCanceledBeforeWrite:
		// A block can arrive just as the caller stops the job: the broker's
		// consumer still offers it to the sink after the context is done.
		reader.cancel()
		return sink.WriteRange(ctx, requested.Offset, data)
	case adversarialRangeInternalCancelThenError:
		// A session/broker internal readContext can cancel while the job context
		// stays live; the reader's classified termination fault must survive.
		internalCtx, cancel := context.WithCancel(ctx)
		cancel()
		_ = sink.WriteRange(internalCtx, requested.Offset, data)
		return reader.err
	case adversarialRangeInternalCancelThenRetry:
		// Model receivercontinuation resuming into the same atomic sink after a
		// retiring generation cancels an in-flight range write.
		half := max(1, length/2)
		if err := sink.WriteRange(ctx, requested.Offset, data.Slice(0, half)); err != nil {
			return err
		}
		internalCtx, cancel := context.WithCancel(ctx)
		cancel()
		if err := sink.WriteRange(internalCtx, requested.Offset+uint64(half), data.Slice(half, length)); !errors.Is(err, context.Canceled) {
			return errors.New("expected internal cancellation rejection")
		}
		return sink.WriteRange(ctx, requested.Offset+uint64(half), data.Slice(half, length))
	case adversarialRangeInternalCancelThenReopened:
		internalCtx, cancel := context.WithCancel(ctx)
		cancel()
		_ = sink.WriteRange(internalCtx, requested.Offset, data)
		changedRev := descriptor.FileRevision()
		changedRev[0] ^= 1
		changedGeometry, err := content.NewFileGeometry(descriptor.ExactSize()+1, descriptor.Geometry().ChunkSize())
		if err != nil {
			return err
		}
		next, err := content.NewFileRevisionDescriptor(
			descriptor.ShareInstance(), descriptor.FileID(), changedRev, changedGeometry, descriptor.ModifiedTime(),
		)
		if err != nil {
			return err
		}
		return content.NewRevisionReopenedError(descriptor, next)
	default:
		return errors.New("unsupported adversarial range-reader mode")
	}
}

func TestTransferJobAtomicallyRejectsMalformedRangeReaderOutput(t *testing.T) {
	readerFailure := errors.New("range source disconnected after write")
	for _, test := range []struct {
		name         string
		reader       adversarialRangeReader
		wantContract bool
		wantCause    error
	}{
		{name: "extra future range", reader: adversarialRangeReader{mode: adversarialRangeExtraFuture}, wantContract: true},
		{name: "outside requested range", reader: adversarialRangeReader{mode: adversarialRangeOutside}, wantContract: true},
		{name: "duplicate bytes", reader: adversarialRangeReader{mode: adversarialRangeDuplicate}, wantContract: true},
		{name: "partial nil success", reader: adversarialRangeReader{mode: adversarialRangePartial}, wantContract: true},
		{
			name:      "reader error after complete buffered write",
			reader:    adversarialRangeReader{mode: adversarialRangeErrorAfterWrite, err: readerFailure},
			wantCause: readerFailure,
		},
		{
			name:         "reader swallows sink violation",
			reader:       adversarialRangeReader{mode: adversarialRangeSwallowedViolation, err: readerFailure},
			wantContract: true,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			job, output := newAtomicRangeSinkJob(t, test.reader)
			result := job.Run(context.Background())
			if result.Outcome != DirectTreeOutcomePaused || result.TerminationCause == nil ||
				result.Settlement.Kind() != DirectTreeSettlementPaused || result.SettlementFailure != nil {
				t.Fatalf("atomic range result = %+v", result)
			}
			if test.wantContract {
				if normalizedFault(result.TerminationCause) != fault.DependencyContractFault() {
					t.Fatalf("termination cause = %v, want range-reader dependency contract", result.TerminationCause)
				}
			} else if normalizedFault(result.TerminationCause) != fault.DependencyContractFault() {
				t.Fatalf("termination cause = %v, want unknown reader error to fail closed", result.TerminationCause)
			}
			transaction := output.transactions["windshare/file.bin"]
			if transaction == nil || !transaction.pending.IsEmpty() || !transaction.durable.IsEmpty() ||
				transaction.commitCalls != 0 || transaction.pauseCalls != 1 || output.pauseCalls != 1 {
				t.Fatalf("malformed reader touched output: transaction=%+v pauseCalls=%d", transaction, output.pauseCalls)
			}
			if len(result.Files) != 1 || result.Files[0].Stage != FailureBlockTransfer ||
				result.Files[0].Settlement.Kind() != FilePaused {
				t.Fatalf("file failure = %+v", result.Files)
			}
			if result.Progress.VerifiedBytes != 0 || result.Progress.NewlyVerifiedBytes != 0 ||
				result.Progress.PublishedFiles != 0 {
				t.Fatalf("rejected or duplicate wire bytes advanced progress: %+v", result.Progress)
			}
		})
	}
}

func TestTransferJobCancellationDuringRangeWriteStaysCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	job, output := newAtomicRangeSinkJob(t, adversarialRangeReader{mode: adversarialRangeCanceledBeforeWrite, cancel: cancel})
	result := job.Run(ctx)
	if result.Outcome != DirectTreeOutcomePaused || result.TerminationFault.Valid() ||
		result.TerminationInterruption != TransferInterruptionCanceled {
		t.Fatalf("cancelled range write result: outcome=%v fault=%v interruption=%v cause=%v",
			result.Outcome, result.TerminationFault, result.TerminationInterruption, result.TerminationCause)
	}
	if len(result.Files) != 1 || result.Files[0].Settlement.Kind() != FilePaused || result.Files[0].Fault.Valid() {
		t.Fatalf("cancelled range write file = %+v", result.Files)
	}
	if transaction := output.transactions["windshare/file.bin"]; transaction == nil || transaction.commitCalls != 0 {
		t.Fatalf("cancelled range write committed output: %+v", transaction)
	}
}

func TestTransferJobInternalReadCancelPreservesReaderOutcome(t *testing.T) {
	protocolFault := mustSessionFault(fault.ScopeSessionTerminal, fault.SessionProtocol)
	transportFault := mustSessionFault(fault.ScopeSessionTerminal, fault.SessionTransport)
	for _, test := range []struct {
		name      string
		err       error
		wantFault fault.Fault
	}{
		{
			name:      "session protocol fault",
			err:       fault.Wrap(protocolFault, errors.New("peer violated protocol")),
			wantFault: protocolFault,
		},
		{
			name:      "session transport fault",
			err:       fault.Wrap(transportFault, errors.New("peer ended the session")),
			wantFault: transportFault,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			job, output := newAtomicRangeSinkJob(t, adversarialRangeReader{
				mode: adversarialRangeInternalCancelThenError,
				err:  test.err,
			})
			result := job.Run(context.Background())
			if result.Outcome != DirectTreeOutcomePaused || result.TerminationInterruption != 0 ||
				result.TerminationFault != test.wantFault {
				t.Fatalf("result outcome=%v fault=%v interruption=%v cause=%v; want paused, %v, none",
					result.Outcome, result.TerminationFault, result.TerminationInterruption, result.TerminationCause, test.wantFault)
			}
			if len(result.Files) != 1 || result.Files[0].Fault != test.wantFault || result.Files[0].Interruption != 0 {
				t.Fatalf("file failure = %+v, want fault %v without interruption", result.Files, test.wantFault)
			}
			if transaction := output.transactions["windshare/file.bin"]; transaction == nil || transaction.commitCalls != 0 {
				t.Fatalf("failed range write committed output: %+v", transaction)
			}
		})
	}

	t.Run("revision reopened after internal cancel", func(t *testing.T) {
		job, output := newAtomicRangeSinkJob(t, adversarialRangeReader{
			mode: adversarialRangeInternalCancelThenReopened,
		})
		result := job.Run(context.Background())
		wantFault := mustSourceFault(fault.ScopeFileLocal, fault.SourceRevisionChanged)
		if result.Outcome != DirectTreeOutcomePartial || result.TerminationInterruption != 0 ||
			result.TerminationFault.Valid() || result.SourceDriftFault != wantFault {
			t.Fatalf("reopened result outcome=%v fault=%v interruption=%v drift=%v",
				result.Outcome, result.TerminationFault, result.TerminationInterruption, result.SourceDriftFault)
		}
		if len(result.Files) != 1 || result.Files[0].Fault != wantFault || result.Files[0].Interruption != 0 {
			t.Fatalf("reopened file = %+v, want %v without interruption", result.Files, wantFault)
		}
		if transaction := output.transactions["windshare/file.bin"]; transaction == nil || transaction.commitCalls != 0 {
			t.Fatalf("reopened range write committed output: %+v", transaction)
		}
	})
}

func TestTransferJobRangeWriteRecoversAfterInternalContextCancel(t *testing.T) {
	job, output := newAtomicRangeSinkJob(t, adversarialRangeReader{mode: adversarialRangeInternalCancelThenRetry})
	result := job.Run(context.Background())
	if result.Outcome != DirectTreeOutcomeSuccess || result.SucceededFiles != 1 ||
		result.TerminationCause != nil || result.TerminationInterruption != 0 {
		t.Fatalf("recovered range write result = %+v", result)
	}
	if transaction := output.transactions["windshare/file.bin"]; transaction == nil || transaction.commitCalls != 1 {
		t.Fatalf("recovered range write did not commit output: %+v", transaction)
	}
}

func TestAtomicRequestedRangeSinkEnforcesAllocationAndArithmeticBounds(t *testing.T) {
	target := func(context.Context, uint64, []byte) error { return nil }
	for _, requested := range []content.Range{
		{},
		{Offset: 2, End: 1},
		{Offset: 0, End: maximumAtomicRequestedRangeSize + 1},
	} {
		if _, err := newAtomicRequestedRangeSink(requested, target); !isJobTerminalError(err) || normalizedFault(err) != fault.DependencyContractFault() {
			t.Fatalf("request %v error = %v, want bounded dependency contract", requested, err)
		}
	}
	maximum, err := newAtomicRequestedRangeSink(
		content.Range{Offset: math.MaxUint64 - maximumAtomicRequestedRangeSize, End: math.MaxUint64},
		target,
	)
	if err != nil || uint64(len(maximum.data)) != maximumAtomicRequestedRangeSize {
		t.Fatalf("maximum atomic request = (bytes=%d, err=%v)", len(maximum.data), err)
	}
	if err := maximum.WriteRange(context.Background(), math.MaxUint64, content.BorrowPlaintext([]byte{1})); !isJobTerminalError(err) || normalizedFault(err) != fault.DependencyContractFault() {
		t.Fatalf("overflowing write error = %v, want dependency contract", err)
	}
}

type attributedWindowLane struct {
	id          uint32
	probe       *exactWindowProbe
	assignments chan<- uint32
}

func (lane attributedWindowLane) FetchBlock(
	ctx context.Context,
	demand transferlanes.Demand, received func(uint64),
) (records.BlockRecord, error) {
	if received != nil {
		length, _ := demand.Descriptor.Geometry().BlockPlainLength(demand.Index)
		received(uint64(length))
	}
	select {
	case lane.assignments <- lane.id:
	case <-ctx.Done():
		return records.BlockRecord{}, ctx.Err()
	}
	return lane.probe.FetchBlock(ctx, demand, nil)
}

func TestTransferJobPipelinesSingleFileAcrossAvailableLanes(t *testing.T) {
	share := transferID[catalog.ShareInstance](210)
	root := transferID[catalog.DirectoryID](211)
	file := transferID[catalog.FileID](212)
	exactSize := uint64(defaultFileReadWindowBlocks * catalog.MinChunkSize)
	descriptor := jobDescriptor(t, share, file, 213, exactSize)
	opened, err := NewOpenedRevision(transferID[RevisionHandle](214), descriptor)
	if err != nil {
		t.Fatal(err)
	}
	recordSet := make([]records.BlockRecord, defaultFileReadWindowBlocks)
	for index := range recordSet {
		recordSet[index] = transferRecord(t, descriptor, uint64(index))
	}
	probe := newExactWindowProbe(recordSet)
	assignments := make(chan uint32, defaultFileReadWindowBlocks)
	lanes, err := transferlanes.New(transferlanes.Config{
		ProtocolSessionID: transferID[protocolsession.ProtocolSessionID](215),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer lanes.Close()
	for laneID := uint32(1); laneID <= 2; laneID++ {
		if err := lanes.Add(
			transferlanes.Identity{ID: laneID}, transferlanes.RouteRelay, attributedWindowLane{id: laneID, probe: probe, assignments: assignments},
		); err != nil {
			t.Fatal(err)
		}
	}
	process, err := NewPlaintextBudget(exactSize * 3)
	if err != nil {
		t.Fatal(err)
	}
	broker, err := NewBlockBroker(BlockBrokerConfig{
		ShareInstance: descriptor.ShareInstance(),
		Blocks:        lanes,
		MaxBytes:      exactSize * 3,
		ProcessBudget: process,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer broker.Close()
	output := newJobOutput(share)
	rules, err := NewSelectionRules(true, nil)
	if err != nil {
		t.Fatal(err)
	}
	job, err := newTestTransferJob(t, testTransferJobConfig{
		ShareInstance: share,
		SyntheticRoot: root,
		Rules:         rules,
		Catalog: failingCatalog{
			snapshots: map[catalog.DirectoryID]catalog.DirectorySnapshot{
				root: jobSnapshot(t, share, root, 216, jobEntry(t, file, "parallel.bin", exactSize)),
			},
			failures: make(map[catalog.DirectoryID]error),
		},
		Revisions: &jobRevisionClient{
			opened: map[catalog.FileID]OpenedRevision{file: opened}, failures: make(map[catalog.FileID]error),
		},
		Blocks: jobBrokerReader{broker}, Materializer: output,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	completed := make(chan JobResult, 1)
	go func() { completed <- job.Run(ctx) }()
	usedLanes := make(map[uint32]struct{}, 2)
	for range defaultFileReadWindowBlocks {
		select {
		case laneID := <-assignments:
			usedLanes[laneID] = struct{}{}
		case <-ctx.Done():
			t.Fatal(context.Cause(ctx))
		}
	}
	if len(usedLanes) != 2 {
		t.Fatalf("single-file window used lanes %v, want relay and peer lanes", usedLanes)
	}
	// Lane assignment precedes the probe's active count. Hold every response
	// until all fetches enter the probe so the measured window proves overlap.
	for range defaultFileReadWindowBlocks {
		select {
		case <-probe.started:
		case <-ctx.Done():
			t.Fatal(context.Cause(ctx))
		}
	}
	for range defaultFileReadWindowBlocks {
		select {
		case probe.release <- struct{}{}:
		case <-ctx.Done():
			t.Fatal(context.Cause(ctx))
		}
	}
	select {
	case result := <-completed:
		if result.Outcome != DirectTreeOutcomeSuccess || result.SucceededFiles != 1 {
			t.Fatalf("parallel single-file result = %+v", result)
		}
	case <-ctx.Done():
		t.Fatal(context.Cause(ctx))
	}
	if probe.peak.Load() != int64(defaultFileReadWindowBlocks) {
		t.Fatalf("single-file block peak = %d, want %d", probe.peak.Load(), defaultFileReadWindowBlocks)
	}
}

func newAtomicRangeSinkJob(t *testing.T, reader RangeReader) (*TransferJob, *jobOutput) {
	t.Helper()
	share := transferID[catalog.ShareInstance](200)
	root := transferID[catalog.DirectoryID](201)
	file := transferID[catalog.FileID](202)
	exactSize := 2 * uint64(catalog.MinChunkSize)
	descriptor := jobDescriptor(t, share, file, 203, exactSize)
	opened, err := NewOpenedRevision(transferID[RevisionHandle](204), descriptor)
	if err != nil {
		t.Fatal(err)
	}
	output := newJobOutput(share)
	rules, err := NewSelectionRules(true, nil)
	if err != nil {
		t.Fatal(err)
	}
	job, err := newTestTransferJob(t, testTransferJobConfig{
		ShareInstance: share,
		SyntheticRoot: root,
		Rules:         rules,
		Catalog: failingCatalog{
			snapshots: map[catalog.DirectoryID]catalog.DirectorySnapshot{
				root: jobSnapshot(t, share, root, 205, jobEntry(t, file, "file.bin", exactSize)),
			},
			failures: make(map[catalog.DirectoryID]error),
		},
		Revisions: &jobRevisionClient{
			opened: map[catalog.FileID]OpenedRevision{file: opened}, failures: make(map[catalog.FileID]error),
		},
		Blocks:       reader,
		Materializer: output,
	})
	if err != nil {
		t.Fatal(err)
	}
	return job, output
}

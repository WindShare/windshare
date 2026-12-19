package transfer

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"sync"
	"sync/atomic"

	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/content"
	"github.com/windshare/windshare/core/downloadmetrics"
	"github.com/windshare/windshare/core/transfer/fault"
	transferlanes "github.com/windshare/windshare/core/transfer/lanes"
	"github.com/windshare/windshare/core/transfer/revisionwait"
)

type rangeBlockResult struct {
	index uint64
	block deliveredBlock
	err   error
}

const (
	// Keep the output transaction atomic at the same bounded window the broker
	// can keep in flight. A wider request would only add receiver memory because
	// the broker cannot make additional upstream progress concurrently.
	defaultFileReadWindowBlocks     = DefaultConcurrentBlocks
	maximumAtomicRequestedRangeSize = uint64(defaultFileReadWindowBlocks * catalog.MaxChunkSize)
)

// RangeSink receives verified plaintext in offset order. Its reservation lasts
// only for the call. Sinks that need longer-lived storage must copy the view.
type RangeSink interface {
	WriteRange(context.Context, uint64, content.Plaintext) error
}

type RangeSinkFunc func(context.Context, uint64, content.Plaintext) error

func (function RangeSinkFunc) WriteRange(ctx context.Context, offset uint64, data content.Plaintext) error {
	return function(ctx, offset, data)
}

// Only complete, independently buffered ranges cross the output boundary.
type rangeWriter func(context.Context, uint64, []byte) error

type atomicRequestedRangeSink struct {
	mu              sync.Mutex
	target          rangeWriter
	requested       content.Range
	data            []byte
	covered         []content.Range
	count           uint64
	contractFailure error
	sealed          bool
}

func newAtomicRequestedRangeSink(
	requested content.Range,
	target rangeWriter,
) (*atomicRequestedRangeSink, error) {
	if target == nil || requested.Offset >= requested.End {
		return nil, rangeReaderContractError(errors.New("requested range is empty or has no output sink"))
	}
	length := requested.End - requested.Offset
	maxInt := uint64(^uint(0) >> 1)
	if length > maximumAtomicRequestedRangeSize || length > maxInt {
		return nil, rangeReaderContractError(errors.New("requested range exceeds the atomic protocol bound"))
	}
	return &atomicRequestedRangeSink{
		target: target, requested: requested,
		data: make([]byte, int(length)),
	}, nil
}

func (sink *atomicRequestedRangeSink) WriteRange(
	ctx context.Context,
	offset uint64,
	data content.Plaintext,
) error {
	sink.mu.Lock()
	defer sink.mu.Unlock()
	if sink.contractFailure != nil {
		return sink.contractFailure
	}
	if sink.sealed {
		return sink.failContractLocked(errors.New("range reader wrote after returning"))
	}
	if err := ctx.Err(); err != nil {
		// A canceled call context is not a range-reader contract breach and may
		// belong to a retiring session generation or broker teardown while the job
		// remains live. Reject the write without mutating or poisoning the sink so
		// session replacement can finish the range and the job boundary classifies
		// termination against the authoritative job context.
		return err
	}
	if data.Len() == 0 || offset < sink.requested.Offset || offset >= sink.requested.End ||
		uint64(data.Len()) > sink.requested.End-offset {
		return sink.failContractLocked(errors.New("range write escapes the requested interval"))
	}
	start := offset - sink.requested.Offset
	end := start + uint64(data.Len())
	if !sink.admitCoverageLocked(content.Range{Offset: start, End: end}) {
		return sink.failContractLocked(errors.New("range write overlaps bytes already supplied"))
	}
	data.CopyTo(sink.data[int(start):int(end)])
	sink.count += uint64(data.Len())
	return nil
}

func (sink *atomicRequestedRangeSink) admitCoverageLocked(candidate content.Range) bool {
	index := sort.Search(len(sink.covered), func(index int) bool {
		return sink.covered[index].Offset >= candidate.Offset
	})
	mergeLeft := index > 0 && sink.covered[index-1].End == candidate.Offset
	if index > 0 && sink.covered[index-1].End > candidate.Offset {
		return false
	}
	mergeRight := index < len(sink.covered) && sink.covered[index].Offset == candidate.End
	if index < len(sink.covered) && sink.covered[index].Offset < candidate.End {
		return false
	}
	first, last := index, index
	if mergeLeft {
		first--
		candidate.Offset = sink.covered[first].Offset
	}
	if mergeRight {
		candidate.End = sink.covered[index].End
		last++
	}
	// Canonical intervals make validation proportional to collaborator writes,
	// not bytes. A bitmap would turn every 32 MiB pipeline window into tens of
	// millions of bookkeeping operations before any output I/O could begin.
	updated := make([]content.Range, 0, len(sink.covered)+1-(last-first))
	updated = append(updated, sink.covered[:first]...)
	updated = append(updated, candidate)
	updated = append(updated, sink.covered[last:]...)
	sink.covered = updated
	return true
}

func (sink *atomicRequestedRangeSink) Flush(ctx context.Context) error {
	if sink == nil {
		return rangeReaderContractError(errors.New("range reader returned no atomic sink"))
	}
	sink.mu.Lock()
	if sink.contractFailure != nil {
		err := sink.contractFailure
		sink.mu.Unlock()
		return err
	}
	if sink.sealed {
		err := sink.failContractLocked(errors.New("requested range was flushed more than once"))
		sink.mu.Unlock()
		return err
	}
	if sink.count != uint64(len(sink.data)) {
		err := sink.failContractLocked(errors.New("range reader returned before covering the requested interval"))
		sink.mu.Unlock()
		return err
	}
	if err := ctx.Err(); err != nil {
		sink.mu.Unlock()
		return fault.FromCancellation(ctx, err)
	}
	sink.sealed = true
	target, offset, data := sink.target, sink.requested.Offset, sink.data
	sink.mu.Unlock()
	return normalizeOutputBoundary(ctx, target(ctx, offset, data))
}

func (sink *atomicRequestedRangeSink) ContractFailure() error {
	if sink == nil {
		return rangeReaderContractError(errors.New("range reader returned no atomic sink"))
	}
	sink.mu.Lock()
	defer sink.mu.Unlock()
	return sink.contractFailure
}

func (sink *atomicRequestedRangeSink) failContractLocked(cause error) error {
	if sink.contractFailure == nil {
		sink.contractFailure = rangeReaderContractError(cause)
	}
	return sink.contractFailure
}

func rangeReaderContractError(cause error) error {
	return fault.DependencyContract(errors.Join(errRangeReaderContract, cause))
}

func (b *BlockBroker) beginDownloadWait() func() {
	metrics := b.downloadMetrics.Load()
	if metrics == nil {
		return func() {}
	}
	return metrics.Pending()
}

// The consumer receives only requested bytes; authenticated alignment over-read
// stays in the broker and cannot inflate per-download route fractions.
func (b *BlockBroker) observeDownloadSlice(descriptor content.FileRevisionDescriptor, start, end uint64, route downloadmetrics.Route) {
	metrics := b.downloadMetrics.Load()
	if metrics == nil {
		return
	}
	revision := fmt.Sprintf("%v/%v/%v", descriptor.ShareInstance(), descriptor.FileID(), descriptor.FileRevision())
	metrics.Delivered(revision, start, end, route)
}

// ReadRange requests only the file-local blocks intersecting requested. The
// sink sees exact requested bytes; first/last block over-read never escapes the
// broker and is strictly less than two chunk lengths in total.
func (b *BlockBroker) ReadRange(
	ctx context.Context,
	leaseID content.LeaseID,
	descriptor content.FileRevisionDescriptor,
	requested content.Range,
	sink RangeSink,
) error {
	if !b.beginRead() {
		return ErrBrokerClosed
	}
	defer b.readers.Done()
	if sink == nil {
		return errors.New("range read requires a sink")
	}
	if _, err := content.NewRangeSet([]content.Range{requested}); err != nil || requested.End > descriptor.ExactSize() {
		return errors.Join(ErrInvalidDemand, err)
	}
	if _, err := validateDemand(b.share, leaseID, descriptor, requested.Offset/uint64(descriptor.Geometry().ChunkSize())); err != nil {
		return err
	}
	chunkSize := uint64(descriptor.Geometry().ChunkSize())
	first := requested.Offset / chunkSize
	last := (requested.End - 1) / chunkSize
	readContext, cancel := context.WithCancel(ctx)
	stopLifecycle := context.AfterFunc(b.lifecycle, cancel)
	defer func() { stopLifecycle(); cancel() }()
	results := make(chan rangeBlockResult, b.maxConcurrentBlocks)
	var admission rangeAdmission
	admission.next.Store(first)
	admission.frontier.Store(first)
	launch := func(index uint64) {
		go func() {
			consumer := b.rangeConsumer(index, &admission)
			block, err := b.getBlock(readContext, leaseID, descriptor, index, consumer)
			results <- rangeBlockResult{index: index, block: block, err: err}
		}()
	}
	nextLaunch := first
	nextWrite := first
	inflight := 0
	for inflight < b.maxConcurrentBlocks && nextLaunch <= last {
		launch(nextLaunch)
		nextLaunch++
		inflight++
	}
	pending := make(map[uint64]deliveredBlock, b.maxConcurrentBlocks)
	defer func() { cancel(); releaseRangeBlocks(pending, results, inflight) }()
	for nextWrite <= last {
		endWait := b.beginDownloadWait()
		select {
		case <-ctx.Done():
			endWait()
			return ctx.Err()
		case result := <-results:
			endWait()
			inflight--
			if result.err != nil {
				return fmt.Errorf("read file-local block %d: %w", result.index, b.normalizeReadStop(ctx, result.err))
			}
			pending[result.index] = result.block
		}
		for {
			block, ready := pending[nextWrite]
			if !ready {
				break
			}
			if err := b.writeRangeBlock(readContext, descriptor, requested, sink, nextWrite*chunkSize, block); err != nil {
				return b.normalizeReadStop(ctx, err)
			}
			block.close()
			delete(pending, nextWrite)
			nextWrite++
			admission.frontier.Store(nextWrite)
			if nextLaunch <= last {
				launch(nextLaunch)
				nextLaunch++
				inflight++
			}
		}
		if inflight == 0 && nextWrite <= last {
			return ErrBlockIdentity
		}
	}
	return nil
}

type rangeAdmission struct {
	next       atomic.Uint64
	frontier   atomic.Uint64
	lastServed atomic.Uint64
}

func (b *BlockBroker) rangeConsumer(index uint64, admission *rangeAdmission) *blockConsumer {
	var admitted atomic.Bool
	return &blockConsumer{
		ready: func() bool { return admitted.Load() || index == admission.next.Load() },
		order: func() transferlanes.WorkOrder {
			frontier := admission.frontier.Load()
			var distance uint64
			if index > frontier {
				distance = index - frontier
			}
			return transferlanes.WorkOrder{Distance: distance, LastServed: admission.lastServed.Load()}
		},
		served: admission.lastServed.Store,
		admitted: func() {
			if admitted.CompareAndSwap(false, true) {
				admission.next.Add(1)
				b.process.Wake()
			}
		},
	}
}

func (block deliveredBlock) close() {
	block.reservation.Release()
}

func releaseRangeBlocks(pending map[uint64]deliveredBlock, results <-chan rangeBlockResult, inflight int) {
	for _, block := range pending {
		block.close()
	}
	for range inflight {
		result := <-results
		result.block.close()
	}
}

func (b *BlockBroker) normalizeReadStop(ctx context.Context, err error) error {
	// readContext links b.lifecycle so Stop unblocks in-flight reads and sink
	// writes. When the caller context is still live, translate that internal
	// cancellation back to ErrBrokerClosed so callers never mistake broker
	// teardown for caller cancellation.
	if ctx.Err() == nil && b.lifecycle.Err() != nil && errors.Is(fault.BoundaryCancellation(err), context.Canceled) {
		return ErrBrokerClosed
	}
	return err
}

func (b *BlockBroker) writeRangeBlock(ctx context.Context, descriptor content.FileRevisionDescriptor,
	requested content.Range, sink RangeSink, offset uint64, block deliveredBlock) error {
	data := block.data
	start := max(requested.Offset, offset) - offset
	end := min(requested.End, offset+uint64(data.Len())) - offset
	if start >= end || end > uint64(data.Len()) {
		return ErrBlockIdentity
	}
	b.observeDownloadSlice(descriptor, offset+start, offset+end, block.route)
	return sink.WriteRange(ctx, offset+start, data.Slice(int(start), int(end)))
}

func (r *jobRun) transferMissingRanges(
	ctx context.Context,
	plan plannedFile,
	opened OpenedRevision,
	transaction FileTransaction,
	progress *fileTransferProgress,
) (bool, error) {
	retainedOutput := progress != nil && progress.retainsRanges
	if progress == nil {
		return false, r.settleFailedFile(
			ctx, plan, opened, transaction, FailureFileOutput, outputContractFault(nil), false, progress,
		)
	}
	if !retainedOutput && !progress.trusted.Ranges().IsEmpty() {
		return false, r.settleFailedFile(
			ctx, plan, opened, transaction, FailureFileOutput, outputContractFault(nil), false, progress,
		)
	}
	missing, err := MissingRanges(opened.Descriptor.ExactSize(), progress.trusted.Ranges())
	if err != nil {
		return false, r.settleFailedFile(
			ctx, plan, opened, transaction, FailureFileOutput, outputContractFault(err), false, progress,
		)
	}
	wrote := false
	chunk := uint64(opened.Descriptor.Geometry().ChunkSize())
	for _, current := range missing.Ranges() {
		for offset := current.Offset; offset < current.End; {
			if cause := context.Cause(ctx); cause != nil {
				return false, r.settleFailedFile(
					ctx, plan, opened, transaction, FailureBlockTransfer,
					fault.FromCancellation(ctx, cause), false, progress,
				)
			}
			// RangeReader owns the bounded block pipeline. Passing one chunk at a
			// time here serialized the production job even though BlockBroker and
			// LaneSet were already designed for concurrent, cross-lane dispatch.
			next := min(
				current.End,
				((offset/chunk)+uint64(defaultFileReadWindowBlocks))*chunk,
			)
			requested := content.Range{Offset: offset, End: next}
			if !retainedOutput && requested.Offset != progress.transientEnd {
				return false, r.settleFailedFile(
					ctx, plan, opened, transaction, FailureFileOutput, outputContractFault(nil), false, progress,
				)
			}
			transferred, transferErr := r.transferRequestedRange(
				ctx, plan, opened, transaction, progress, requested,
			)
			if transferErr != nil || !transferred {
				return false, transferErr
			}
			if !wrote {
				r.traceFileLifecycle(TransferFileFirstWrite, plan, nil)
				wrote = true
			}
			offset = next
		}
	}
	complete := RangesCoverFile(opened.Descriptor.ExactSize(), progress.trusted.Ranges())
	if !retainedOutput {
		complete = progress.transientEnd == opened.Descriptor.ExactSize()
	}
	if !complete {
		return false, r.settleFailedFile(
			ctx, plan, opened, transaction, FailureFileOutput, outputContractFault(nil), false, progress,
		)
	}
	return true, nil
}

func (r *jobRun) transferRequestedRange(
	ctx context.Context,
	plan plannedFile,
	opened OpenedRevision,
	transaction FileTransaction,
	progress *fileTransferProgress,
	requested content.Range,
) (bool, error) {
	buffered, err := r.readRequestedRange(ctx, plan, opened, requested, transaction.WriteRange)
	if contractErr := buffered.ContractFailure(); contractErr != nil {
		err = contractErr
	}
	if err != nil {
		if _, reopened := errors.AsType[*content.RevisionReopenedError](err); reopened {
			return false, err
		}
		policy := lifecyclePolicyFor(err)
		if invalidator, ok := r.job.blocks.(interface {
			InvalidateRevision(catalog.FileID, content.FileRevision)
		}); ok && policy.invalidatedRevision() {
			invalidator.InvalidateRevision(plan.file, opened.Descriptor.FileRevision())
		}
		return false, r.settleFailedFile(
			ctx, plan, opened, transaction, FailureBlockTransfer, err, policy.shouldRetire(), progress,
		)
	}
	if !progress.beginPending(requested) {
		return false, r.settleFailedFile(
			ctx, plan, opened, transaction, FailureFileOutput, outputContractFault(nil), false, progress,
		)
	}
	// The interval is pending before the write: cancellation can make a
	// completed write look failed, and a pause may still persist its bytes.
	if err := buffered.Flush(ctx); err != nil {
		stage := FailureFileOutput
		if errors.Is(err, errRangeReaderContract) {
			stage = FailureBlockTransfer
		}
		return false, r.settleFailedFile(
			ctx, plan, opened, transaction, stage, err, false, progress,
		)
	}
	// Authentication fills a bounded range buffer; only the materializer's
	// acceptance measures consumer progress for connection exploration.
	if observer, ok := r.job.blocks.(interface{ RecordOutput(uint64) }); ok {
		observer.RecordOutput(requested.Length())
	}
	acknowledgement, rawCheckpointErr := transaction.Accept(ctx)
	err = normalizeOutputBoundary(ctx, rawCheckpointErr)
	if err != nil {
		return false, r.settleFailedFile(
			ctx, plan, opened, transaction, FailureFileOutput, err, false, progress,
		)
	}
	checkpoint := acknowledgement.Accepted()
	nextProgress := *progress
	persistedDelta, persistenceValid := nextProgress.observePersistence(acknowledgement)
	delta, valid := nextProgress.acknowledge(transaction, checkpoint)
	if !valid || !persistenceValid {
		return false, r.settleFailedFile(
			ctx, plan, opened, transaction, FailureFileOutput, outputContractFault(nil), false, progress,
		)
	}
	*progress = nextProgress
	r.job.progress.addNewlyVerified(delta)
	r.job.progress.replaceRestartReusable(0, persistedDelta)
	return true, nil
}

func checkpointExactlyAdvances(
	transaction FileTransaction,
	prior VerifiedRanges,
	requested content.Range,
	next VerifiedRanges,
) bool {
	requestedSet, err := content.NewRangeSet([]content.Range{requested})
	if err != nil {
		return false
	}
	expected, err := MergeRanges(prior.Ranges(), requestedSet)
	return err == nil && next.Binding() == transaction.Binding() &&
		(next.Retention() == prior.Retention() || prior.Retention() == RangesAfterRestart && next.Retention() == RangesInProcess) &&
		next.CheckpointGeneration() > prior.CheckpointGeneration() &&
		exactRangeSetsEqual(next.Ranges(), expected)
}

func checkpointAcknowledgesTransientWrite(
	transaction FileTransaction,
	prior VerifiedRanges,
	next VerifiedRanges,
) bool {
	return next.Binding() == transaction.Binding() && next.Retention() == RangesTransient && prior.Retention() == RangesTransient && next.Ranges().IsEmpty() &&
		next.CheckpointGeneration() > prior.CheckpointGeneration()
}

func exactRangeSetsEqual(left, right content.RangeSet) bool {
	leftRanges, rightRanges := left.Ranges(), right.Ranges()
	if len(leftRanges) != len(rightRanges) {
		return false
	}
	for index := range leftRanges {
		if leftRanges[index] != rightRanges[index] {
			return false
		}
	}
	return true
}

func rangesContain(available, required content.RangeSet) bool {
	availableRanges := available.Ranges()
	availableIndex := 0
	for _, requiredRange := range required.Ranges() {
		for availableIndex < len(availableRanges) && availableRanges[availableIndex].End < requiredRange.End {
			availableIndex++
		}
		if availableIndex == len(availableRanges) || availableRanges[availableIndex].Offset > requiredRange.Offset ||
			availableRanges[availableIndex].End < requiredRange.End {
			return false
		}
	}
	return true
}

// A fresh lease can encounter the same authenticated capacity constraint as the
// first open. Reuse the job's single capacity coordinator and trace namespace;
// only this bounded uncommitted range buffer is rebuilt when it must wait.
func (r *jobRun) readRequestedRange(ctx context.Context, plan plannedFile, opened OpenedRevision, requested content.Range, target rangeWriter) (*atomicRequestedRangeSink, error) {
	attempt := revisionOpenAttempt{run: r, plan: plan}
	for {
		buffered, err := newAtomicRequestedRangeSink(requested, target)
		if err != nil {
			return buffered, err
		}
		beforeSession := r.job.protocolSessionID()
		rawErr := r.job.blocks.ReadRange(ctx, opened.Handle, opened.Descriptor, requested, buffered)
		signal, busy := revisionwait.MatchCapacitySignal(rawErr)
		if busy {
			retry, waitErr := attempt.waitForCapacity(ctx, beforeSession, OpenedRevision{}, signal)
			if retry {
				continue
			}
			return buffered, waitErr
		}
		attempt.finishWait(ctx, rawErr)
		// This typed result precedes fault normalization because it is a request
		// to settle and readmit a file, with evidence needed by that transition.
		if reopened, ok := errors.AsType[*content.RevisionReopenedError](rawErr); ok {
			if reopened == nil || reopened.Previous() != opened.Descriptor {
				return buffered, normalizeSourceBoundary(ctx, ErrBlockIdentity)
			}
			return buffered, reopened
		}
		return buffered, normalizeSourceBoundary(ctx, rawErr)
	}
}

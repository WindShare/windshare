package lanes

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/windshare/windshare/core/framechannel"

	"github.com/windshare/windshare/core/content/records"
	"github.com/windshare/windshare/core/transfer/fault"
	"github.com/windshare/windshare/core/transfer/lanescheduling"
)

// The wake cadence trades native scheduler overhead against rescue latency.
const (
	rescuePollInterval   = 100 * time.Millisecond
	minimumCapacityRetry = 2 * time.Second
	maximumCapacityRetry = time.Minute
	maxSameLaneRetries   = 3
)

type laneResult struct {
	state         *laneState
	record        records.BlockRecord
	err           error
	normalized    *fault.BoundaryError
	notAdmitted   bool
	reassignable  bool
	sameLaneRetry bool
}

func (r laneResult) samplingOutcome(ctx context.Context) lanescheduling.SamplingOutcome {
	if r.err == nil {
		return lanescheduling.SampleCompleted
	}
	// A winner selected later cannot turn a caller cancellation into a lost race.
	if r.normalized.Canceled() && AttemptSuperseded(ctx) {
		return lanescheduling.SampleSuperseded
	}
	_, waiting := errors.AsType[*framechannel.BandwidthWaitError](r.err)
	if r.normalized.Canceled() || r.notAdmitted || waiting || r.sameLaneRetry {
		return lanescheduling.SampleCancelled
	}
	return lanescheduling.SampleFailed
}

type laneRoundKind uint8

const (
	laneRoundSucceeded laneRoundKind = iota + 1
	laneRoundFailed
	laneRoundInterrupted
)

type laneRoundResult struct {
	kind     laneRoundKind
	record   Block
	failures []laneResult
	err      error
}

type laneRoundDecision struct {
	done   chan struct{}
	winner *laneState
}

// Fetch returns the first consumer-validated block. Canceled competing attempts
// retain their capacity until they exit; Close joins that remaining ownership.
func (s *Set) Fetch(
	ctx context.Context,
	request Request,
) (Block, error) {
	validate := request.Validate
	if err := ctx.Err(); err != nil {
		return Block{}, err
	}
	if validate == nil {
		return Block{}, fault.DependencyContract(ErrInvalidRequest).Project(ErrInvalidRequest)
	}
	if !s.beginFetch() {
		return Block{}, ErrClosed
	}
	defer s.fetches.Done()
	attempted := make(map[Identity]struct{}, MaxDemandAttempts)
	failures := laneFailureSet{}
	var pendingReassignments []laneResult
	supplemented := false
	totalAttempts := 0
	sameLaneRetries := 0
	defer func() {
		s.resolveLaneReassignments(pendingReassignments, false)
	}()
	for totalAttempts < MaxDemandAttempts && len(attempted) < MaxDemandAttempts {
		candidates, exhausted, err := s.candidates(ctx, attempted, request)
		if err != nil {
			normalized := fault.Require(normalizeSourceBoundary(ctx, err))
			return Block{}, normalized.Project(err)
		}
		if exhausted {
			if failures.failure == nil {
				failures = exhaustedRouteFailure()
			}
			return Block{}, failures.failure.Project(failures.diagnostic)
		}
		// Reassignment is an admitted action, not an inference from a retryable
		// error. Candidate selection has already reserved the subsequent round.
		s.resolveLaneReassignments(pendingReassignments, true)
		pendingReassignments = nil
		for _, state := range candidates {
			attempted[state.identity] = struct{}{}
		}
		round := s.runLaneRound(ctx, request, candidates, attempted, MaxDemandAttempts-totalAttempts, &supplemented)
		switch round.kind {
		case laneRoundSucceeded:
			return round.record, nil
		case laneRoundInterrupted:
			return Block{}, round.err
		case laneRoundFailed:
			var reassignable bool
			failures, reassignable = reduceLaneFailures(failures, round.failures)
			if !reassignable {
				return Block{}, failures.failure.Project(failures.diagnostic)
			}
			// A completed cancellation boundary permits retrying this same live
			// lane after its cooldown (congestion consumes no failure budget) or
			// up to maxSameLaneRetries times when the peer declined a stale ID.
			settleRoundFailures(attempted, round.failures, &totalAttempts, &sameLaneRetries)
			pendingReassignments = round.failures
		}
	}
	return Block{}, failures.failure.Project(failures.diagnostic)
}

func settleRoundFailures(
	attempted map[Identity]struct{},
	failures []laneResult,
	totalAttempts *int,
	sameLaneRetries *int,
) {
	for _, failure := range failures {
		if _, waiting := errors.AsType[*framechannel.BandwidthWaitError](failure.err); waiting && failure.reassignable {
			delete(attempted, failure.state.identity)
			continue
		}
		*totalAttempts++
		if failure.sameLaneRetry && *sameLaneRetries < maxSameLaneRetries {
			*sameLaneRetries++
			delete(attempted, failure.state.identity)
		}
	}
}

func (s *Set) beginFetch() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return false
	}
	// Registration shares the closed-state lock with Stop so Close cannot begin
	// a join while an admitted fetch is still about to select its first round.
	s.fetches.Add(1)
	return true
}

func (s *Set) runLaneRound(
	ctx context.Context,
	request Request,
	candidates []*laneAdmission,
	attempted map[Identity]struct{},
	remainingAttempts int,
	supplemented *bool,
) laneRoundResult {
	demand, validate := request.Demand, request.Validate
	raceContext, cancel := context.WithCancelCause(ctx)
	stopLifecycle := context.AfterFunc(s.lifecycle, func() { cancel(ErrClosed) })
	decision := &laneRoundDecision{done: make(chan struct{})}
	var pendingRescue *pendingAdmission
	defer func() {
		close(decision.done)
		stopLifecycle()
		if decision.winner != nil {
			cancel(errBlockSuperseded)
		} else {
			cancel(nil)
		}
		s.withdrawRescue(pendingRescue)
	}()
	results := make(chan laneResult, MaxDemandAttempts)
	for _, state := range candidates {
		go s.fetchLane(raceContext, demand, validate, state, decision, results, state.purpose)
	}
	active := len(candidates)
	var rescueChanged <-chan struct{}
	startRescue := func() {
		if *supplemented || len(candidates) != 1 || active >= remainingAttempts || raceContext.Err() != nil {
			return
		}
		if pendingRescue == nil {
			pendingRescue = s.queueRescue(raceContext, request, attempted, candidates[0])
		}
		if pendingRescue == nil {
			return
		}
		state, changed, done := s.takeRescue(pendingRescue)
		rescueChanged = changed
		if done {
			pendingRescue = nil
		}
		if state == nil {
			return
		}
		attempted[state.identity] = struct{}{}
		*supplemented = true
		active++
		go s.fetchLane(raceContext, demand, validate, state, decision, results, lanescheduling.Rescue)
	}
	rescue := s.after(rescuePollInterval)
	failures := make([]laneResult, 0, active)
	for active > 0 {
		startRescue()
		select {
		case <-raceContext.Done():
			return interruptedLaneRound(ctx)
		case <-rescueChanged:
		case <-rescue:
			if !*supplemented {
				rescue = s.after(rescuePollInterval)
			} else {
				rescue = nil
			}
		case result := <-results:
			// Cancellation and its lane result can become ready together. The
			// demand owner determines the outcome, not select's ready-case choice.
			if raceContext.Err() != nil {
				return interruptedLaneRound(ctx)
			}
			active--
			if result.err == nil {
				decision.winner = result.state
				return laneRoundResult{kind: laneRoundSucceeded, record: s.attestBlock(result.state, result.record)}
			}
			failures = append(failures, result)
		}
	}
	if laneResultsReassignable(failures) {
		s.holdLaneReassignments(failures)
	}
	return laneRoundResult{kind: laneRoundFailed, failures: failures}
}

func interruptedLaneRound(ctx context.Context) laneRoundResult {
	err := ctx.Err()
	if err == nil {
		err = ErrClosed
	}
	return laneRoundResult{kind: laneRoundInterrupted, err: err}
}

func (a *laneAdmission) releaseCapacity() {
	if a.release != nil {
		release := a.release
		a.release = nil
		release()
	}
}

func (s *Set) fetchLane(
	ctx context.Context,
	demand Demand,
	validate func(records.BlockRecord) error,
	admission *laneAdmission,
	decision *laneRoundDecision,
	results chan<- laneResult,
	purpose lanescheduling.Purpose,
) {
	defer s.attempts.Done()
	state := admission.laneState
	defer admission.releaseCapacity()
	if purpose != lanescheduling.Content {
		defer func() {
			s.mu.Lock()
			s.exploration.Release(purpose)
			s.notifyAdmissionChangedLocked()
			s.mu.Unlock()
		}()
	}
	started := admission.started
	bytes := blockDemandBytes(demand)
	if slog.Default().Enabled(ctx, slog.LevelDebug) {
		s.mu.Lock()
		queued, rate := state.performance.PendingBytes, state.performance.BytesPerSecond
		s.mu.Unlock()
		unqueued, overlap := admission.permit.Reservation()
		slog.DebugContext(ctx, "content lane dispatched",
			"protocol_session_id", s.sessionID, "lane_id", state.identity.ID, "lane_epoch", state.identity.Epoch,
			"file_id", demand.Descriptor.FileID(), "block_index", demand.Index, "route", state.route,
			"purpose", purpose, "expected_ms", admission.expected.Duration.Milliseconds(),
			"first_receipt_ms", admission.load.FirstReceiptDelay.Milliseconds(),
			"response_sample_bytes", admission.load.Response.Bytes, "overlap_ms", overlap.Milliseconds(),
			"unqueued_ms", unqueued.Milliseconds(), "waited_ms", admission.waited.Milliseconds(),
			"ranked_lane_id", admission.ranked.ID, "ranked_lane_epoch", admission.ranked.Epoch,
			"frontier_basis", admission.frontier.Basis, "frontier_current_ms", admission.frontier.Current.Milliseconds(),
			"frontier_trial_ms", admission.frontier.Trial.Milliseconds(),
			"queue_ms", lanescheduling.EstimateQueue(admission.load).Milliseconds(),
			"ranking_ms", lanescheduling.EstimateForRanking(admission.load, bytes).Duration.Milliseconds(),
			"service_bytes_per_second", admission.load.BytesPerSecond,
			"delivery_evidence", admission.expected.Evidence, "rescue_reason", admission.rescueReason,
			"pending_bytes", queued, "bytes_per_second", rate)
	}
	var record records.BlockRecord
	fetchErr := ctx.Err()
	if fetchErr == nil {
		record, fetchErr = admission.source.FetchBlock(ctx, demand, func(bytes uint64) {
			s.mu.Lock()
			if admission.permit.Receive(bytes, s.now()) {
				s.notifyAdmissionChangedLocked()
			}
			s.mu.Unlock()
		})
	}
	if fetchErr == nil {
		fetchErr = validate(record)
	}
	notAdmitted := isDemandNotAdmitted(fetchErr)
	sameLaneRetry := isDemandRetryableAfterRetirement(fetchErr)
	normalized := fault.Require(normalizeSourceBoundary(ctx, fetchErr))
	canceled := normalized.Canceled()
	reassignable := !canceled && (notAdmitted || sameLaneRetry || isDemandReassignableAfterRetirement(fetchErr))
	result := laneResult{
		state: state, err: fetchErr, normalized: normalized, notAdmitted: notAdmitted,
		reassignable: reassignable, sameLaneRetry: !canceled && sameLaneRetry,
	}
	outcome := result.samplingOutcome(ctx)
	elapsed := s.now().Sub(started)
	s.mu.Lock()
	now := s.now()
	admission.permit.Settle(outcome, now)
	state.performance.Complete(now, bytes, outcome == lanescheduling.SampleCompleted)
	if outcome == lanescheduling.SampleSuperseded {
		state.performance.Superseded(bytes, elapsed)
	}
	if purpose != lanescheduling.Rescue {
		state.sampling.Settled(bytes, now, outcome)
	}
	var watchClearance func(<-chan struct{}, <-chan struct{})
	if !s.closed && !state.retired {
		watchClearance = s.watchCapacityClearanceLocked
	}
	if waiting, retryAt := state.capacity.settle(s.now(), fetchErr, reassignable, watchClearance); waiting {
		slog.DebugContext(ctx, "content lane waiting for relay bandwidth",
			"protocol_session_id", s.sessionID, "lane_id", state.identity.ID,
			"lane_epoch", state.identity.Epoch, "retry_at", retryAt)
	}
	// Completion can change preferred-lane ordering even if receipt capacity
	// was already available; capacity-only edge notifications cannot replace it.
	s.notifyAdmissionChangedLocked()
	s.mu.Unlock()
	if fetchErr != nil {
		// Failed outcomes carry no plaintext. Return their capacity before
		// publication, independently of the round's later settlement bookkeeping.
		record = records.BlockRecord{}
		admission.releaseCapacity()
	}
	result.record = record
	results <- result
	<-decision.done
	if fetchErr == nil && decision.winner == state && slog.Default().Enabled(ctx, slog.LevelDebug) {
		slog.DebugContext(ctx, "content lane delivered",
			"protocol_session_id", s.sessionID, "lane_id", state.identity.ID, "lane_epoch", state.identity.Epoch,
			"file_id", demand.Descriptor.FileID(), "block_index", demand.Index, "purpose", purpose,
			"expected_ms", admission.expected.Duration.Milliseconds(), "elapsed_ms", elapsed.Milliseconds(), "useful_bytes", bytes)
	}
	s.finish(state, record, fetchErr, canceled, decision.winner == state)
}

func (s *Set) finish(
	state *laneState,
	record records.BlockRecord,
	err error,
	canceled bool,
	selected bool,
) {
	s.mu.Lock()
	if selected {
		state.settlement.addDelivered(uint64(record.DataLength()))
		s.recordContentActivityLocked(state, uint64(record.DataLength()))
	}
	state.inflight--
	if state.inflight == 0 && state.capacity.canRecover() {
		// Clearance may have arrived before the last in-flight attempt drained.
		s.notifyAdmissionChangedLocked()
	}
	if err != nil {
		_, waiting := errors.AsType[*framechannel.BandwidthWaitError](err)
		state.recordFailure(canceled || waiting || isDemandRetryableAfterRetirement(err))
	} else {
		state.failures = 0
	}
	settlement := s.settleLaneLocked(state)
	s.mu.Unlock()
	s.publishLaneSettlement(settlement)
}

func (s *Set) watchCapacityClearanceLocked(clearance <-chan struct{}, stop <-chan struct{}) {
	s.watchers.Go(func() {
		select {
		case <-clearance:
			s.mu.Lock()
			if !s.closed {
				s.notifyAdmissionChangedLocked()
			}
			s.mu.Unlock()
		case <-stop:
		case <-s.lifecycle.Done():
		}
	})
}

func (state *laneState) recordFailure(canceled bool) {
	if canceled {
		return
	}
	if state.failures < maximumLaneFailures {
		state.failures++
	}
	state.settlement.addFailure()
}

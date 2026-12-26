package lanes

import (
	"cmp"
	"context"
	"slices"
	"time"

	"github.com/windshare/windshare/core/transfer/lanescheduling"
)

const priorityAgingWindow = time.Second

type pendingAdmission struct {
	ctx             context.Context
	request         Request
	attempted       map[Identity]struct{}
	rescueOf        *laneAdmission
	rescueTrace     *rescueTrace
	firstCreditWait *creditWait
	resolved        chan struct{}
	queuedAt        time.Time
	sequence        uint64
	order           WorkOrder
	selected        []*laneAdmission
	exhausted       bool
	err             error
	done            bool
	capacityChanged <-chan struct{}
	probeAt         time.Time
	blocked         CapacityBlock
}

func (s *Set) candidates(ctx context.Context, attempted map[Identity]struct{}, request Request) ([]*laneAdmission, bool, error) {
	s.mu.Lock()
	s.allocationSequence++
	pending := &pendingAdmission{ctx: ctx, request: request, attempted: attempted, queuedAt: s.now(), sequence: s.allocationSequence}
	s.pending = append(s.pending, pending)
	defer func() {
		s.mu.Lock()
		s.pending = slices.DeleteFunc(s.pending, func(item *pendingAdmission) bool { return item == pending })
		s.mu.Unlock()
	}()
	for {
		s.allocatePendingLocked()
		if pending.done {
			s.mu.Unlock()
			return pending.selected, pending.exhausted, pending.err
		}
		changed, capacityChanged, probeAt := s.admissionChanged, pending.capacityChanged, pending.probeAt
		var probe <-chan time.Time
		if !probeAt.IsZero() {
			probe = s.after(max(0, probeAt.Sub(s.now())))
		}
		s.mu.Unlock()
		select {
		case <-ctx.Done():
		case <-s.lifecycle.Done():
		case <-changed:
		case <-capacityChanged:
		case <-probe:
		}
		s.mu.Lock()
	}
}

// Every waiter participates in the same allocation pass. Receipt, capacity and
// route changes re-evaluate queued work before any lane can acquire a backlog.
func (s *Set) allocatePendingLocked() {
	now := s.now()
	for _, pending := range s.pending {
		if pending.done {
			continue
		}
		switch {
		case s.closed || s.lifecycle.Err() != nil:
			pending.err, pending.done = ErrClosed, true
		case pending.ctx.Err() != nil:
			pending.err, pending.done = pending.ctx.Err(), true
		default:
			if pending.request.Order != nil {
				pending.order = pending.request.Order()
			}
		}
	}
	slices.SortStableFunc(s.pending, func(left, right *pendingAdmission) int { return comparePending(left, right, now) })
	changed := false
	// A missing frontier takes the next useful credit before ordinary read-ahead
	// can refill the same lane. Waiting rescues hold no physical reservation.
	for _, pending := range s.pending {
		if !pending.done && pending.rescueOf != nil {
			s.allocateRescueLocked(pending, now)
			changed = changed || pending.done
		}
	}
	pass := s.allocationPassLocked(now)
	for _, pending := range s.pending {
		if pending.done || pending.rescueOf != nil {
			continue
		}
		s.allocateOneLocked(pending, &pass)
		changed = changed || pending.done
	}
	// Active rounds need only their own intent's completion, not every shared
	// credit edge; waking all of them would amplify fast-path receipt traffic.
	for _, pending := range s.pending {
		if pending.done && pending.resolved != nil {
			close(pending.resolved)
			pending.resolved = nil
		}
	}
	if changed {
		s.notifyAdmissionChangedLocked()
	}
}

func comparePending(left, right *pendingAdmission, now time.Time) int {
	leftAged, rightAged := now.Sub(left.queuedAt) >= priorityAgingWindow, now.Sub(right.queuedAt) >= priorityAgingWindow
	if leftAged != rightAged {
		if leftAged {
			return -1
		}
		return 1
	}
	if !leftAged {
		if order := cmp.Compare(priorityRank(left.order.Priority), priorityRank(right.order.Priority)); order != 0 {
			return order
		}
	}
	if order := cmp.Compare(left.order.Distance, right.order.Distance); order != 0 {
		return order
	}
	if order := cmp.Compare(left.order.LastServed, right.order.LastServed); order != 0 {
		return order
	}
	return cmp.Compare(left.sequence, right.sequence)
}

// The first two frontiers use normal selection. Waiting for receive credit
// already protects a frontier, so a later file can still try a spare lane.
type allocationPass struct {
	now     time.Time
	active  uint32
	waiting [priorityCount]bool
}

func (s *Set) allocationPassLocked(now time.Time) allocationPass {
	pass := allocationPass{now: now}
	for _, state := range s.lanes {
		pass.active += state.inflight
	}
	return pass
}

func (pass allocationPass) canExplore(order WorkOrder) bool {
	if pass.active == 0 {
		return false
	}
	if order.Distance > 0 {
		return true
	}
	return order.Priority != Preview && (pass.active > 1 || pass.waiting[priorityRank(order.Priority)])
}

func (s *Set) allocateOneLocked(pending *pendingAdmission, pass *allocationPass) {
	now := pass.now
	pending.blocked, pending.probeAt, pending.capacityChanged = CapacityNetwork, time.Time{}, nil
	remaining := MaxDemandAttempts - len(pending.attempted)
	ordered, suspended, backedOff := s.eligiblePendingLanesLocked(pending, true)
	if remaining <= 0 || (len(ordered) == 0 && !suspended && !backedOff) {
		pending.exhausted, pending.done = true, true
		return
	}
	if pending.request.Ready != nil {
		readiness := pending.request.Ready()
		if readiness.Kind != CapacityReady {
			pending.blocked, pending.capacityChanged = readiness.Kind, readiness.Changed
			return
		}
	}
	if len(ordered) == 0 {
		// A permitted lane in congestion backoff is a transport supply wait, not a
		// missing or suspended route; keep its cooldown while exposing demand.
		if backedOff {
			pending.blocked = CapacityBackoff
		} else {
			pending.blocked = CapacityRoute
		}
		return
	}
	s.orderLanesLocked(ordered, blockDemandBytes(pending.request.Demand))
	choice := s.pendingCandidateLocked(pending, ordered, *pass)
	candidate, purpose := choice.lane, choice.purpose
	if candidate == nil {
		if pending.order.Distance == 0 {
			pass.waiting[priorityRank(pending.order.Priority)] = true
		}
		return
	}
	admission, wake, err := s.admitLaneLocked(candidate, pending.request.Demand, pending.request.Claim)
	pending.capacityChanged = wake
	if err != nil {
		pending.err, pending.done = err, true
		return
	}
	if admission == nil {
		pending.blocked = CapacityConsumer
		return
	}
	admission.purpose = purpose
	if admission.trace != nil {
		admission.trace.recordChoice(pending, ordered[0].identity, choice.frontier, now)
	}
	candidate.sampling.Offered(blockDemandBytes(pending.request.Demand), now)
	if purpose == lanescheduling.Probe || purpose == lanescheduling.Sample {
		s.exploration.Acquire(purpose, now)
	}
	s.attempts.Add(1)
	pass.active++
	pending.selected, pending.done = []*laneAdmission{admission}, true
}

const (
	previewRank = iota
	downloadRank
	prefetchRank
	priorityCount
)

func priorityRank(priority WorkPriority) int {
	switch priority {
	case Preview:
		return previewRank
	case Prefetch:
		return prefetchRank
	default:
		return downloadRank
	}
}

func (s *Set) eligiblePendingLanesLocked(pending *pendingAdmission, allowRecovery bool) ([]*laneState, bool, bool) {
	now := s.now()
	ordered := make([]*laneState, 0, len(s.lanes))
	suspended := len(s.routeSupplies) != 0
	backedOff := false
	for laneID, hold := range s.contentSuspensions {
		if s.lanes[laneID] == nil && s.contentRoutePolicy.Allows(hold.route) {
			suspended = true
		}
	}
	for _, state := range s.lanes {
		if _, tried := pending.attempted[state.identity]; tried {
			continue
		}
		// Policy exclusion is immutable for this session and cannot promise
		// future availability. Only an explicit hold or route owner can do that.
		if !s.contentRoutePolicy.Allows(state.route) {
			continue
		}
		if s.contentSuspensions[state.identity.ID] != nil {
			suspended = true
			continue
		}
		ready, recoverable, deadline := state.capacity.readiness(now, state.inflight)
		if !ready && (!allowRecovery || !recoverable) {
			backedOff = true
			if !deadline.IsZero() && (pending.probeAt.IsZero() || deadline.Before(pending.probeAt)) {
				pending.probeAt = deadline
			}
			continue
		}
		ordered = append(ordered, state)
	}
	return ordered, suspended, backedOff
}

func (s *Set) orderLanesLocked(ordered []*laneState, bytes uint64) {
	now := s.now()
	slices.SortFunc(ordered, func(left, right *laneState) int {
		return compareLaneDelivery(left, right, bytes, now)
	})
}

func compareLaneDelivery(left, right *laneState, bytes uint64, now time.Time) int {
	if order := cmp.Compare(left.failures, right.failures); order != 0 {
		return order
	}
	leftRank := lanescheduling.EstimateForRanking(left.receive.Load(now), bytes)
	rightRank := lanescheduling.EstimateForRanking(right.receive.Load(now), bytes)
	if order := lanescheduling.CompareDelivery(leftRank, rightRank); order != 0 {
		return order
	}
	leftCost := laneCompletionCost(left, lanescheduling.ConservativeDuration(leftRank))
	rightCost := laneCompletionCost(right, lanescheduling.ConservativeDuration(rightRank))
	if order := cmp.Compare(leftCost, rightCost); order != 0 {
		return order
	}
	if order := cmp.Compare(left.inflight, right.inflight); order != 0 {
		return order
	}
	return cmp.Compare(left.identity.ID, right.identity.ID)
}

type laneChoice struct {
	lane     *laneState
	purpose  lanescheduling.Purpose
	frontier lanescheduling.FrontierComparison
}

// A measured queue can finish first even if it has no receive credit yet.
// Waiting leaves work unassigned so the next credit edge can rerank all lanes.
func primaryLane(ordered []*laneState, bytes, distance uint64, now time.Time) laneChoice {
	first := ordered[0]
	ranked := laneChoice{lane: first, purpose: lanescheduling.Content}
	if len(ordered) == 1 || distance > 0 {
		return ranked
	}
	load := first.receive.Load(now)
	if !load.ExtrapolatesResponse(bytes) {
		return ranked
	}
	for _, lane := range ordered[1:] {
		if lane.failures != first.failures || lane.capacity.kind != capacityReady {
			continue
		}
		stream := lane.receive.Load(now)
		if stream.Evidence != lanescheduling.DeliveryService && !lane.receive.Available() {
			continue
		}
		comparison := lanescheduling.CompareFrontier(stream, load, bytes)
		if comparison.PreferCurrent(laneCostFactor(lane), laneCostFactor(first)) {
			return laneChoice{lane: lane, purpose: lanescheduling.Content, frontier: comparison}
		}
	}
	return ranked
}

func (s *Set) pendingCandidateLocked(pending *pendingAdmission, ordered []*laneState, pass allocationPass) laneChoice {
	now := pass.now
	bytes := blockDemandBytes(pending.request.Demand)
	primary := primaryLane(ordered, bytes, pending.order.Distance, now)
	if pass.canExplore(pending.order) {
		if candidate, purpose := s.exploratoryLaneLocked(pending, ordered, primary.lane, now); candidate != nil {
			return laneChoice{lane: candidate, purpose: purpose}
		}
	}
	if primary.lane.receive.Available() {
		return primary
	}
	if pending.order.Distance == 0 {
		if pending.firstCreditWait == nil && len(ordered) > 1 && s.diagnostics.Enabled() {
			pending.observeCreditWait(ordered, primary, now)
		}
		return laneChoice{}
	}
	var aggregateRate float64
	for _, lane := range ordered {
		load := lane.receive.Load(now)
		if load.Evidence == lanescheduling.DeliveryService {
			aggregateRate += load.BytesPerSecond
		}
	}
	for _, lane := range ordered[1:] {
		if lane.receive.Available() && lanescheduling.FitsReadAhead(lane.receive.EstimateCompletion(bytes, now), bytes, pending.order.Distance, aggregateRate) {
			return laneChoice{lane: lane, purpose: lanescheduling.Content}
		}
	}
	return laneChoice{}
}

func (s *Set) exploratoryLaneLocked(pending *pendingAdmission, ordered []*laneState, primary *laneState, now time.Time) (*laneState, lanescheduling.Purpose) {
	load := primary.receive.Load(now)
	evidence := load.Evidence
	if evidence == lanescheduling.DeliveryUnknown || evidence.Stale() {
		return nil, lanescheduling.Probe
	}
	bytes := blockDemandBytes(pending.request.Demand)
	var probe *laneState
	for _, other := range ordered {
		if other == primary || other.capacity.kind != capacityReady || other.failures != 0 || !other.receive.Available() || other.performance.PendingBytes != 0 {
			continue
		}
		// Several small files may still be in flight while the only bulk
		// frontier is effectively unqueued. A probe must respect that choice.
		if pending.order.Distance == 0 && lanescheduling.CompareFrontier(load, other.receive.Load(now), bytes).Basis == lanescheduling.ProtectMeasured {
			continue
		}
		if other.sampling.Available(bytes, now) && s.exploration.Available(lanescheduling.Sample, now) {
			return other, lanescheduling.Sample
		}
		laneDue := other.receive.ProbeAfter(other.performance.LastAttempt, evidence, pending.order.Distance, bytes, now)
		due := maxTime(s.exploration.NextProbe(), laneDue)
		if now.Before(due) {
			if pending.probeAt.IsZero() || due.Before(pending.probeAt) {
				pending.probeAt = due
			}
			continue
		}
		if probe == nil || other.performance.LastAttempt.Before(probe.performance.LastAttempt) {
			probe = other
		}
	}
	if probe != nil && s.exploration.Available(lanescheduling.Probe, now) {
		return probe, lanescheduling.Probe
	}
	return nil, lanescheduling.Probe
}

func maxTime(left, right time.Time) time.Time {
	if left.After(right) {
		return left
	}
	return right
}

// CapacityBlock distinguishes waiting for transport supply from local holdings.
// Connectivity must not grow paths to solve consumer or memory backpressure.
type CapacityBlock uint8

const (
	CapacityReady CapacityBlock = iota
	CapacityNetwork
	CapacityBackoff
	CapacityRoute
	CapacityConsumer
)

type CapacityReadiness struct {
	Kind    CapacityBlock
	Changed <-chan struct{}
}

type SchedulingDemand struct {
	QueuedBlocks         uint64
	QueuedBytes          uint64
	NetworkWaitingBytes  uint64
	CapacityWaitingBytes uint64
	InFlightBytes        uint64
	UsefulBytes          uint64
	OutputBytes          uint64
	UnfinishedBytes      uint64
	RemainingBytes       uint64
	RemainingKnown       bool
}

type RemainingWork struct {
	Bytes uint64
	Known bool
}

type remainingObserver struct{ snapshot func() RemainingWork }

// ObserveRemainingWork follows a job, rather than mistaking its bounded range
// window for the complete selection. Discovery can remain open indefinitely.
func (s *Set) ObserveRemainingWork(snapshot func() RemainingWork) func() {
	observer := &remainingObserver{snapshot: snapshot}
	s.mu.Lock()
	if s.remaining == nil {
		s.remaining = make(map[*remainingObserver]struct{})
	}
	s.remaining[observer] = struct{}{}
	s.mu.Unlock()
	return func() { s.mu.Lock(); delete(s.remaining, observer); s.mu.Unlock() }
}

func (s *Set) SchedulingDemand() SchedulingDemand {
	s.mu.Lock()
	var result SchedulingDemand
	result.OutputBytes = s.outputBytes
	for _, pending := range s.pending {
		if pending.done || pending.ctx.Err() != nil || pending.rescueOf != nil {
			continue
		}
		bytes := blockDemandBytes(pending.request.Demand)
		result.QueuedBlocks++
		result.QueuedBytes += bytes
		if pending.blocked == CapacityNetwork || pending.blocked == CapacityBackoff {
			result.NetworkWaitingBytes += bytes
		}
		if pending.blocked == CapacityConsumer {
			result.CapacityWaitingBytes += bytes
		}
	}
	for _, state := range s.lanes {
		result.InFlightBytes += state.performance.PendingBytes
		result.UnfinishedBytes += state.receive.UnfinishedBytes()
	}
	for _, useful := range s.routeUsefulBytes {
		result.UsefulBytes += useful
	}
	result.RemainingBytes = result.QueuedBytes + result.InFlightBytes
	observers := make([]*remainingObserver, 0, len(s.remaining))
	for observer := range s.remaining {
		observers = append(observers, observer)
	}
	s.mu.Unlock()
	if len(observers) > 0 {
		result.RemainingBytes, result.RemainingKnown = 0, true
		for _, observer := range observers {
			work := observer.snapshot()
			result.RemainingKnown = result.RemainingKnown && work.Known
			if ^uint64(0)-result.RemainingBytes < work.Bytes {
				result.RemainingBytes, result.RemainingKnown = ^uint64(0), false
			} else {
				result.RemainingBytes += work.Bytes
			}
		}
	}
	return result
}

// Output advances after the materializer accepts a range, independently of
// receipt, authentication, and crash-durable checkpoint progress.
func (s *Set) RecordOutput(bytes uint64) {
	s.mu.Lock()
	s.outputBytes += bytes
	s.mu.Unlock()
}

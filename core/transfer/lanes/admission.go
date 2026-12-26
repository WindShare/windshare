package lanes

import (
	"context"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/windshare/windshare/core/transfer/lanescheduling"
)

type laneAdmission struct {
	*laneState
	source       BlockSource
	permit       *lanescheduling.ReceivePermit
	release      func()
	started      time.Time
	expected     lanescheduling.DeliveryEstimate
	trace        *dispatchTrace
	rescueReason lanescheduling.RescueReason
	purpose      lanescheduling.Purpose
}

func (s *Set) admitLaneLocked(state *laneState, demand Demand, claim CapacityClaim) (*laneAdmission, <-chan struct{}, error) {
	if !state.receive.Available() {
		return nil, nil, nil
	}
	bytes := blockDemandBytes(demand)
	source := state.lane
	var releaseSource func()
	if capacity, ok := source.(BlockCapacitySource); ok {
		reserved, changed, err := capacity.TryReserveBlock(demand)
		if reserved.Source == nil {
			return nil, changed, err
		}
		source, releaseSource = reserved.Source, reserved.Release
	}
	var release func()
	if claim != nil {
		var changed <-chan struct{}
		var err error
		release, changed, err = claim()
		if release == nil {
			if releaseSource != nil {
				releaseSource()
			}
			return nil, changed, err
		}
	}
	if releaseSource != nil {
		releaseClaim := release
		release = sync.OnceFunc(func() {
			if releaseClaim != nil {
				releaseClaim()
			}
			releaseSource()
		})
	}
	started := s.now()
	load := state.receive.Load(started)
	expected := lanescheduling.EstimateCompletion(load, bytes)
	permit := state.receive.TryReserve(max(1, bytes), started)
	if permit == nil {
		if release != nil {
			release()
		}
		return nil, nil, nil
	}
	state.performance.Begin(started, bytes)
	state.inflight++
	if state.capacity.kind == capacityWaiting {
		state.capacity.startRecovery()
	}
	admission := &laneAdmission{laneState: state, source: source, permit: permit, release: release,
		started: started, expected: expected, purpose: lanescheduling.Content}
	if s.diagnostics.Enabled() {
		s.dispatchSequence++
		admission.trace = &dispatchTrace{sequence: s.dispatchSequence, load: load,
			pendingBytes: state.performance.PendingBytes, rate: state.performance.BytesPerSecond}
	}
	return admission, nil, nil
}

func laneCompletionCost(state *laneState, duration time.Duration) float64 {
	return lanescheduling.Cost(duration, laneCostFactor(state))
}

func laneCostFactor(state *laneState) float64 {
	if state.route != RouteDirect {
		return lanescheduling.RelayCostFactor
	}
	return 1
}

func (a *laneAdmission) progressLocked(now time.Time) lanescheduling.DeliveryProgress {
	progress := a.permit.Progress(now)
	progress.CarrierRetired = a.retired
	return progress
}

func blockDemandBytes(demand Demand) uint64 {
	bytes, _ := demand.Descriptor.Geometry().BlockPlainLength(demand.Index)
	return uint64(bytes)
}

// A rescue is another intent in the shared allocation queue, not a lane-local
// backlog. Its owner still controls whether any admitted attempt is dispatched.
func (s *Set) queueRescue(ctx context.Context, request Request, attempted map[Identity]struct{}, primary *laneAdmission) *pendingAdmission {
	s.mu.Lock()
	defer s.mu.Unlock()
	if (len(s.lanes) == 1 && s.lanes[primary.identity.ID] == primary.laneState) ||
		(request.Order != nil && request.Order().Distance > 0) {
		return nil
	}
	now, bytes := s.now(), blockDemandBytes(request.Demand)
	progress := primary.progressLocked(now)
	for _, candidate := range s.lanes {
		if _, tried := attempted[candidate.identity]; tried {
			continue
		}
		if s.contentSuspensions[candidate.identity.ID] != nil || !s.contentRoutePolicy.Allows(candidate.route) {
			continue
		}
		if reason := lanescheduling.RescueDecision(progress, primary.expected, candidate.receive.EstimateCompletion(bytes, now)); reason != "" {
			s.allocationSequence++
			pending := &pendingAdmission{ctx: ctx, request: request, attempted: maps.Clone(attempted),
				rescueOf: primary, resolved: make(chan struct{}), queuedAt: now, sequence: s.allocationSequence}
			if primary.trace != nil && s.diagnostics.Enabled() {
				pending.rescueTrace = &rescueTrace{primarySequence: primary.trace.sequence, trigger: reason}
			}
			s.pending = append(s.pending, pending)
			return pending
		}
	}
	return nil
}

func (s *Set) takeRescue(pending *pendingAdmission) (*laneAdmission, <-chan struct{}, bool) {
	s.mu.Lock()
	s.allocatePendingLocked()
	if !pending.done {
		resolved := pending.resolved
		s.mu.Unlock()
		return nil, resolved, false
	}
	s.pending = slices.DeleteFunc(s.pending, func(item *pendingAdmission) bool { return item == pending })
	// Removing the intent transfers sole ownership to this round.
	s.mu.Unlock()
	if len(pending.selected) == 0 {
		s.traceWithdrawal(pending)
		return nil, nil, true
	}
	selected := pending.selected[0]
	pending.selected = nil
	return selected, nil, true
}

func (s *Set) withdrawRescue(pending *pendingAdmission) {
	if pending == nil {
		return
	}
	s.mu.Lock()
	s.pending = slices.DeleteFunc(s.pending, func(item *pendingAdmission) bool { return item == pending })
	var unused *laneAdmission
	var settlement *SettlementSummary
	if len(pending.selected) != 0 {
		unused = pending.selected[0]
		pending.selected = nil
		// A primary can win after another allocator reserves the rescue credit but
		// before this round observes it. Settle that ownership without dispatch.
		unused.performance.Complete(s.now(), blockDemandBytes(pending.request.Demand), false)
		unused.permit.Close()
		unused.inflight--
		settlement = s.settleLaneLocked(unused.laneState)
		s.exploration.Release(lanescheduling.Rescue)
		s.notifyAdmissionChangedLocked()
	}
	s.mu.Unlock()
	if unused != nil {
		s.publishLaneSettlement(settlement)
		unused.releaseCapacity()
		s.attempts.Done()
	}
	s.traceWithdrawal(pending)
}

func (s *Set) allocateRescueLocked(pending *pendingAdmission, now time.Time) {
	pending.blocked, pending.capacityChanged = CapacityNetwork, nil
	if pending.order.Distance > 0 || len(pending.attempted) >= MaxDemandAttempts {
		pending.blockRescue("ineligible")
		return
	}
	ordered, _, _ := s.eligiblePendingLanesLocked(pending, false)
	if len(ordered) == 0 {
		pending.blockRescue("no-candidate")
		return
	}
	bytes := blockDemandBytes(pending.request.Demand)
	s.orderLanesLocked(ordered, bytes)
	progress := pending.rescueOf.progressLocked(now)
	// A low response estimate may win ordinary work without qualifying to
	// overtake a moving stream. Wait for credit on the best justified rescue.
	var best *laneState
	var reason lanescheduling.RescueReason
	for _, candidate := range ordered {
		decision := lanescheduling.RescueDecision(progress, pending.rescueOf.expected, candidate.receive.EstimateCompletion(bytes, now))
		if decision == "" {
			continue
		}
		// A forecast miss justifies a trial only if no stronger rescue is due.
		if decision == lanescheduling.RescueForecastOverdue {
			if best == nil {
				best, reason = candidate, decision
			}
			continue
		}
		best, reason = candidate, decision
		break
	}
	if best == nil {
		pending.blockRescue("no-longer-justified")
		return
	}
	if !best.receive.Available() {
		pending.blockRescue("receive-credit")
		return
	}
	if !s.exploration.Acquire(lanescheduling.Rescue, now) {
		pending.blockRescue("rescue-budget")
		return
	}
	admission, wake, err := s.admitLaneLocked(best, pending.request.Demand, pending.request.Claim)
	pending.capacityChanged = wake
	if admission == nil {
		pending.blockRescue("capacity")
		s.exploration.Release(lanescheduling.Rescue)
		if err != nil {
			pending.err, pending.done = err, true
		}
		return
	}
	admission.purpose, admission.rescueReason = lanescheduling.Rescue, reason
	if admission.trace != nil {
		admission.trace.recordChoice(pending, ordered[0].identity, lanescheduling.FrontierComparison{}, now)
	}
	s.attempts.Add(1)
	pending.selected, pending.done = []*laneAdmission{admission}, true
}

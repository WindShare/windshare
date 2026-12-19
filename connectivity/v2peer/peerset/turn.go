package peerset

import (
	"context"
	"slices"
	"time"

	"github.com/windshare/windshare/connectivity/turnsession"
	"github.com/windshare/windshare/connectivity/v2signal"
	diag "github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/session"
	"github.com/windshare/windshare/core/session/peerslot"
	p "github.com/windshare/windshare/core/session/protocolsession"
	"github.com/windshare/windshare/core/session/turngrant"
	"github.com/windshare/windshare/core/transfer/lanes"
)

const (
	grantResponseTimeout = 8 * time.Second
	turnSettlingPeriod   = 2 * time.Second

	turnReasonContentStalled     = "content_stalled"
	turnReasonCredentialRefresh  = "credential_refresh"
	turnReasonLaneLost           = "lane_lost"
	turnReasonNegotiationFailed  = "negotiation_failed"
	turnReasonOwnerClosed        = "owner_closed"
	turnReasonSessionUnavailable = "session_unavailable"
	turnReasonSessionUnsafe      = "session_unsafe"
)

var turnBackoff = [...]time.Duration{2 * time.Second, 10 * time.Second, 30 * time.Second}

type turnRuntime interface {
	HasUsableLanes() bool
	DetachLane(session.LaneIdentity) bool
	SetTURNControlHandler(func(context.Context, []byte) error)
	SendTURNControl(context.Context, []byte) error
	UsableLaneDone(session.LaneIdentity) (<-chan struct{}, bool)
	RetireLaneIfCovered(session.LaneIdentity, *session.LaneIdentity) bool
}

type turnRetry struct {
	failures int
	due      time.Time
}

func (r *turnRetry) failed(now time.Time) {
	if r.failures < len(turnBackoff) {
		r.due = now.Add(turnBackoff[r.failures])
	}
	if !r.exhausted() {
		r.failures++
	}
}

func (r turnRetry) exhausted() bool          { return r.failures > len(turnBackoff) }
func (r turnRetry) ready(now time.Time) bool { return !r.exhausted() && !now.Before(r.due) }

type turnService struct {
	current, next    *turnLeg
	retry            turnRetry
	awaitingDelivery bool
	role             p.TURNRole
	grant            *receivedTURNGrant
	recheck          time.Time
}

type turnResponse struct {
	received time.Time
	grants   p.TURNGrants
}

type requestState struct {
	mode    p.TURNMode
	service string
	until   time.Time
}
type turnManager struct {
	owner     *ReceiverSession
	trace     turngrant.Trace
	negotiate func(context.Context, v2signal.Binding, p.TURNGrant) (Attempt, error)
	delivered func(session.LaneIdentity) bool
	runtime   turnRuntime
	pool      *peerslot.Pool
	paths     [peerslot.Count]v2signal.PeerPathID
	in        chan turnResponse
	serial    uint64
	wait      map[uint64]requestState
	services  map[string]*turnService
	exhausted map[string]struct{}
	policy    turnsession.Demand
	full      turnRequestPlan
	disabled  bool
	settling  time.Time
}

func newTURNManager(s *ReceiverSession, r turnRuntime, laneSet *lanes.Set) *turnManager {
	id := receiverSessionID(s.config.Lanes)
	s.owner.mu.Lock()
	pool := s.owner.slotPoolLocked(id)
	s.owner.mu.Unlock()
	config := s.config
	var delivered func(session.LaneIdentity) bool
	if laneSet != nil {
		delivered = func(lane session.LaneIdentity) bool {
			return laneSet.HasDelivered(lanes.Identity(lane))
		}
	}
	m := &turnManager{
		owner: s, trace: turngrant.Trace{Sink: config.Trace, Session: id}, runtime: r, pool: pool,
		delivered: delivered,
		in:        make(chan turnResponse, 16), wait: make(map[uint64]requestState),
		services: make(map[string]*turnService), exhausted: make(map[string]struct{}),
		negotiate: func(ctx context.Context, binding v2signal.Binding, grant p.TURNGrant) (Attempt, error) {
			return config.Factory.StartTURNBinding(ctx, config.Signaling, config.Lanes, binding, grant)
		},
	}
	r.SetTURNControlHandler(func(ctx context.Context, b []byte) error {
		g, err := p.DecodeTURNGrants(b)
		if err != nil {
			return err
		}
		select {
		case m.in <- turnResponse{received: s.owner.config.Clock.Now(), grants: g}:
		default:
		}
		return nil
	})
	return m
}
func (m *turnManager) settlingAt(now time.Time) bool {
	return m != nil && now.Before(m.settling)
}

func (m *turnManager) close() { m.runtime.SetTURNControlHandler(nil); m.reset() }

func (m *turnManager) reset() {
	for _, s := range m.services {
		s.next.close()
		s.current.close()
	}
	clear(m.services)
	clear(m.exhausted)
	clear(m.wait)
	m.full = turnRequestPlan{}
	m.policy = turnsession.Demand{}
	m.settling = time.Time{}
}

func (m *turnManager) step(now time.Time, active bool, d lanes.SchedulingDemand, failedLanes []lanes.Identity) {
	if !active || m.owner.ctx.Err() != nil {
		m.reset()
		return
	}
	for {
		select {
		case reply := <-m.in:
			// Queueing until the next throughput tick cannot extend a grant.
			m.accept(reply.received, reply.grants)
		default:
			goto drained
		}
	}
drained:
	for id, r := range m.wait {
		if !now.Before(r.until) {
			delete(m.wait, id)
			m.failed(now, r)
		}
	}
	need := m.policy.Observe(now, d)
	if m.disabled || !m.runtime.HasUsableLanes() {
		need = turnsession.Need{}
	}
	for id, service := range m.services {
		if service.current.slot == nil {
			m.maintainService(now, id, service, need, failedLanes)
		}
	}
	if mode := m.full.next(now, need); mode != 0 && !m.pending("") && m.hasRoom() && m.claimingSlots() == 0 {
		m.request(now, mode, "", "")
	}
	for id, service := range m.services {
		if service.current.slot != nil {
			m.maintainService(now, id, service, need, failedLanes)
		}
	}
}

// Detached services retain their retry history without reserving a place.
// An outstanding targeted request counts once until its reply can claim a slot.
func (m *turnManager) hasRoom() bool {
	claimed := m.claimingSlots()
	occupied := claimed
	for _, s := range m.services {
		if s.current.slot != nil || s.next != nil {
			occupied++
		}
	}
	return occupied < p.MaxGrantsPerMessage && m.pool.Available() > claimed
}

func (m *turnManager) claimingSlots() int {
	claimed := 0
	for _, r := range m.wait {
		if s := m.services[r.service]; s != nil && s.current.slot == nil {
			claimed++
		}
	}
	return claimed
}

func (m *turnManager) laneDelivered(id session.LaneIdentity) bool {
	return m.delivered != nil && m.delivered(id)
}

func (m *turnManager) retireIfCovered(l *turnLeg, successor *session.LaneIdentity) bool {
	if l.stalled {
		l.stalledClose.Store(true)
	}
	if m.runtime.RetireLaneIfCovered(l.lane, successor) {
		return true
	}
	l.stalledClose.Store(false)
	return false
}

func (m *turnManager) settleReplacement(now time.Time, s *turnService) {
	next := s.next
	if next == nil {
		return
	}
	ended := signalled(next.done)
	if !ended && !signalled(next.ready) {
		return
	}
	s.next = nil
	// A successor can start closing between admission and this handoff.
	if !ended && m.retireIfCovered(s.current, &next.lane) {
		s.current.close()
		s.current = next
		return
	}
	next.close()
	s.retry.failed(now)
}

func (m *turnManager) observeLegLifecycle(now time.Time, s *turnService) {
	l := s.current
	if l.stop == nil {
		return
	}
	if signalled(l.done) {
		wasStalled := l.stalled
		l.retire()
		m.settling = now.Add(turnSettlingPeriod)
		if !wasStalled {
			s.retry.failed(now)
		}
		return
	}
	if !signalled(l.ready) {
		return
	}
	if !l.counted {
		l.counted = true
		if !s.awaitingDelivery {
			s.retry = turnRetry{}
		}
		m.settling = now.Add(turnSettlingPeriod)
	}
	// A stall-recovered leg must prove real block delivery before regaining a
	// fresh retry budget; otherwise a persistent blackhole churns indefinitely.
	if s.awaitingDelivery && !l.stalled && m.laneDelivered(l.lane) {
		s.awaitingDelivery = false
		s.retry = turnRetry{}
	}
}

func (m *turnManager) observeStalledLeg(now time.Time, s *turnService, failedLanes []lanes.Identity) bool {
	l := s.current
	if l.stop == nil || !signalled(l.ready) || signalled(l.done) {
		return false
	}
	stalledNow := slices.Contains(failedLanes, lanes.Identity(l.lane))
	if stalledNow && !l.stalled {
		l.stalled = true
		s.awaitingDelivery = true
		s.retry.failed(now)
	}
	if l.stalled && s.next == nil && m.retireIfCovered(l, nil) {
		l.retire()
		m.settling = now.Add(turnSettlingPeriod)
	}
	return stalledNow
}

// A live path can renew while it carries the last block. Once unavailable,
// it has to qualify for recovery even if its renewal was already in flight.
func (m *turnManager) serviceDemand(now time.Time, s *turnService, need turnsession.Need, stalledNow bool) string {
	if !need.NetworkWork {
		return ""
	}
	l := s.current
	if l.stop != nil && !l.stalled {
		if l.refresh.IsZero() || now.Before(l.refresh) {
			return ""
		}
		if !need.Recover(s.role) {
			if done, usable := m.runtime.UsableLaneDone(l.lane); !usable || signalled(done) {
				return ""
			}
		}
		return turnReasonCredentialRefresh
	}
	if !stalledNow && !need.Recover(s.role) {
		return ""
	}
	if l.stalled || s.awaitingDelivery {
		return turnReasonContentStalled
	}
	return turnReasonLaneLost
}

func (m *turnManager) maintainService(
	now time.Time,
	id string,
	s *turnService,
	need turnsession.Need,
	failedLanes []lanes.Identity,
) {
	m.settleReplacement(now, s)
	m.observeLegLifecycle(now, s)
	stalledNow := m.observeStalledLeg(now, s, failedLanes)
	l := s.current
	// A healthy predecessor may still deliver while issuance is blocked.
	// Once lost, it must not reserve space for an idle or cooling service.
	if l.stop == nil && s.next == nil && l.slot != nil && (now.Before(s.recheck) || (s.role == p.TURNRoleFallback && !need.Recover(s.role))) {
		l.close()
		if now.Before(s.recheck) {
			m.full.backfill()
		}
	}
	if (l.stop == nil || l.stalled) && s.next == nil && (s.retry.exhausted() || m.disabled) && !m.pending(id) {
		if l.stalled && l.stop != nil {
			l.stalledClose.Store(true)
		}
		l.close()
		// New service IDs can appear after discovery. Remember exhausted IDs
		// across the bounded full requests without charging them a service place.
		delete(m.services, id)
		m.exhausted[id] = struct{}{}
		return
	}
	if s.next != nil || (l.stop != nil && !signalled(l.ready)) {
		return
	}
	if now.Before(s.recheck) || !s.retry.ready(now) || m.pending(id) || m.disabled {
		return
	}
	reason := m.serviceDemand(now, s, need, stalledNow)
	if reason == "" {
		return
	}
	if l.slot == nil && (!m.hasRoom() || m.pending("")) {
		return
	}
	if s.grant != nil && m.activateGrant(now, s) {
		return
	}
	m.request(now, p.TURNAll, id, reason)
}

func (m *turnManager) pending(id string) bool {
	for _, r := range m.wait {
		if r.service == id {
			return true
		}
	}
	return false
}
func (m *turnManager) failed(now time.Time, r requestState) {
	if r.service == "" {
		m.full.batch(r.mode).retry.failed(now)
	} else if s := m.services[r.service]; s != nil {
		s.retry.failed(now)
	}
}

func (m *turnManager) request(now time.Time, mode p.TURNMode, service, reason string) {
	if service == "" {
		m.full.begin(now, mode)
	}
	m.serial++
	d := p.TURNDemand{RequestID: m.serial, Mode: mode}
	if service != "" {
		fields := diag.Fields{"request_id": diag.Uint(d.RequestID)}
		if reason != "" {
			fields["reason"] = diag.Text(reason)
		}
		d.ServiceIDs = []string{service}
		m.trace.Event("turn_refresh_requested", service, fields)
	}
	body, _ := p.EncodeTURNDemand(d)
	m.wait[d.RequestID] = requestState{mode, service, now.Add(grantResponseTimeout)}
	m.trace.Event("turn_demand_sent", service, diag.Fields{"request_id": diag.Uint(d.RequestID), "mode": diag.Uint(uint64(mode))})
	m.owner.work.Go(func() {
		ctx, cancel := context.WithTimeout(m.owner.ctx, grantResponseTimeout)
		defer cancel()
		_ = m.runtime.SendTURNControl(ctx, body)
	})
}
func (m *turnManager) accept(now time.Time, g p.TURNGrants) {
	r, ok := m.wait[g.RequestID]
	if !ok {
		return
	}
	delete(m.wait, g.RequestID)
	m.trace.Event("turn_grants_received", r.service, diag.Fields{
		"request_id": diag.Uint(g.RequestID), "mode": diag.Uint(uint64(r.mode)),
		"status": diag.Uint(uint64(g.Status)), "has_fallback": diag.Bool(g.HasFallback),
		"parallel_recheck_ms": diag.Uint(g.Recheck.ParallelMS), "fallback_recheck_ms": diag.Uint(g.Recheck.FallbackMS),
	})
	if g.Status == p.TURNUnconfigured {
		m.disabled = true
		return
	}
	if r.service == "" {
		m.full.observe(now, r.mode, g.Recheck)
	} else if s := m.services[r.service]; s != nil && len(g.Grants) == 0 && g.Recheck != (p.TURNRecheck{}) {
		// An idle fallback may already have released its slot. Only the
		// first deferral frees its outstanding claim for discovery.
		if s.current.slot == nil && s.recheck.IsZero() {
			m.full.backfill()
		}
		s.recheck = recheckDeadline(now, max(g.Recheck.ParallelMS, g.Recheck.FallbackMS))
		return
	}
	if g.Status == p.TURNRetryLater {
		m.failed(now, r)
		return
	}
	matched := false
	for _, grant := range g.Grants {
		if r.service == "" || r.service == grant.ServiceID {
			m.storeGrant(now, grant, r.service != "")
			matched = true
		}
	}
	if r.service == "" {
		if g.Status == p.TURNPartialRetryable {
			m.full.batch(r.mode).retry.failed(now)
		} else {
			m.full.batch(r.mode).complete = true
		}
	} else if !matched {
		m.failed(now, r)
	}
}

// Replies can outlive the pressure or lane that triggered them. Only
// maintainService may spend a slot, after observing this tick's lane losses.
func (m *turnManager) storeGrant(now time.Time, grant p.TURNGrant, refresh bool) {
	s := m.services[grant.ServiceID]
	if s == nil {
		if _, spent := m.exhausted[grant.ServiceID]; spent || refresh || !m.hasRoom() {
			return
		}
		s = &turnService{current: &turnLeg{}, role: grant.Role}
		m.services[grant.ServiceID] = s
	} else if !refresh || s.next != nil {
		// Full responses can replay live grants and must not renew their lanes.
		return
	}
	s.recheck = time.Time{}
	s.grant = &receivedTURNGrant{value: grant, received: now}
}

func (m *turnManager) activateGrant(now time.Time, s *turnService) bool {
	grant, ok := s.grant.at(now)
	if m.trace.Sink.Enabled() {
		m.trace.Event("turn_grant_evaluated", s.grant.value.ServiceID, diag.Fields{
			"grant_id": diag.Identity(s.grant.value.GrantID[:]),
			"age_ms":   diag.Millis(now.Sub(s.grant.received)), "reusable": diag.Bool(ok),
		})
	}
	s.grant = nil
	if !ok {
		return false
	}
	m.connectService(now, s, grant)
	return true
}

func (m *turnManager) connectService(now time.Time, s *turnService, grant p.TURNGrant) {
	target := s.current
	protect := target.stop != nil && signalled(target.ready) && !signalled(target.done) &&
		!m.retireIfCovered(target, nil)
	if protect {
		target = &turnLeg{}
	} else {
		target.retire()
	}
	if target.slot == nil {
		slot, err := m.pool.Acquire()
		if err != nil {
			s.retry.failed(now)
			return
		}
		target.slot = slot
	}
	if protect {
		s.next = target
	}
	m.start(now, target, grant)
}

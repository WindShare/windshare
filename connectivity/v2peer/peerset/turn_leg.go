package peerset

import (
	"context"
	"io"
	"sync/atomic"
	"time"

	"github.com/windshare/windshare/connectivity/v2peer"
	"github.com/windshare/windshare/connectivity/v2signal"
	diag "github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/session"
	"github.com/windshare/windshare/core/session/peerslot"
	p "github.com/windshare/windshare/core/session/protocolsession"
)

const maximumRenewalDelay = 24*time.Hour - 30*time.Second

// A grant can wait for demand without holding a peer slot. The sender's
// remaining lifetime and renewal window keep running during that wait.
type receivedTURNGrant struct {
	value    p.TURNGrant
	received time.Time
}

func (r receivedTURNGrant) at(now time.Time) (p.TURNGrant, bool) {
	g := r.value
	if g.ValidForMS == 0 {
		return g, true
	}
	elapsed := uint64(max(0, (now.Sub(r.received) + time.Millisecond - 1).Milliseconds()))
	renew := min(g.RenewAfterMS, uint64(maximumRenewalDelay.Milliseconds()))
	if elapsed >= renew {
		return p.TURNGrant{}, false
	}
	g.ValidForMS -= elapsed
	g.RenewAfterMS = renew - elapsed
	return g, true
}

type turnLeg struct {
	counted      bool
	stalled      bool
	stalledClose atomic.Bool
	slot         *peerslot.Lease
	stop         context.CancelFunc
	done, ready  chan struct{}
	lane         session.LaneIdentity
	refresh      time.Time
}

func (l *turnLeg) retire() {
	if l.stop != nil {
		l.stop()
		<-l.done
		l.stop = nil
	}
	l.stalled = false
	l.stalledClose.Store(false)
}
func (l *turnLeg) close() {
	if l != nil {
		l.retire()
		l.slot.Close()
		l.slot = nil
	}
}
func signalled(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

func (m *turnManager) start(now time.Time, l *turnLeg, g p.TURNGrant) {
	ctx, cancel := context.WithCancel(m.owner.ctx)
	l.stop, l.ready, l.done = cancel, make(chan struct{}), make(chan struct{})
	l.lane = session.LaneIdentity{}
	l.counted = false
	l.stalled = false
	l.stalledClose.Store(false)
	l.refresh = time.Time{}
	if g.RenewAfterMS > 0 {
		l.refresh = now.Add(time.Duration(g.RenewAfterMS) * time.Millisecond)
	}
	ordinal, err := l.slot.Next()
	if err != nil {
		close(l.done)
		return
	}
	path := &m.paths[ordinal.Slot]
	var attempt v2signal.AttemptID
	m.owner.owner.mu.Lock()
	if *path == (v2signal.PeerPathID{}) {
		_, err = io.ReadFull(m.owner.owner.config.Random, path[:])
	}
	if err == nil {
		_, err = io.ReadFull(m.owner.owner.config.Random, attempt[:])
	}
	m.owner.owner.mu.Unlock()
	if err != nil {
		close(l.done)
		return
	}
	binding := v2signal.Binding{Purpose: v2signal.TURNRelay, PeerPathID: *path, PeerSlot: ordinal.Slot, AttemptID: attempt, AttemptSequence: ordinal.Sequence}
	go m.runLeg(ctx, l, g, binding)
}

func (m *turnManager) runLeg(ctx context.Context, l *turnLeg, g p.TURNGrant, binding v2signal.Binding) {
	defer close(l.done)
	reason := turnReasonNegotiationFailed
	defer func() {
		if l.stalledClose.Load() && reason != turnReasonSessionUnsafe {
			reason = turnReasonContentStalled
		}
		m.tracePath("turn_path_closed", g, binding, l.lane, reason)
	}()
	a, err := m.negotiate(ctx, binding, g)
	if err != nil {
		return
	}
	var lane session.LaneIdentity
	defer func() {
		if a != nil {
			_ = a.Close()
			if admittedLane, ok := a.Lane(); ok {
				m.runtime.DetachLane(admittedLane)
			}
			// Joining a.Close() can surface a raced SessionUnsafe outcome that lost
			// a select race against ctx.Done() or occurred on an early exit.
			if outcome := a.Outcome(); outcome.RequiresSessionClose() {
				reason = turnReasonSessionUnsafe
				m.abortUnsafeSession(outcome)
			}
		} else if lane.ID != 0 {
			m.runtime.DetachLane(lane)
		}
	}()
	select {
	case <-a.Done():
	case <-ctx.Done():
		reason = turnReasonOwnerClosed
		return
	}
	outcome := a.Outcome()
	if outcome.RequiresSessionClose() {
		reason = turnReasonSessionUnsafe
		return
	}
	admittedLane, ok := a.Lane()
	if !ok || !outcome.Admitted() {
		if outcome.Disposition() == v2peer.ReceiverDispositionSessionUnavailable {
			reason = turnReasonSessionUnavailable
		}
		return
	}
	// The attempt has already retired signaling and confirmed an admitted outcome;
	// drop it before long-lived lane supervision so ReceiverAttempt can be reclaimed.
	a = nil
	lane = admittedLane
	if ctx.Err() != nil {
		reason = turnReasonOwnerClosed
		return
	}
	done, usable := m.runtime.UsableLaneDone(lane)
	if !usable || signalled(done) {
		reason = turnReasonLaneLost
		return
	}
	l.lane = lane
	close(l.ready)
	m.tracePath("turn_path_admitted", g, binding, lane, "")
	reason = m.superviseLeg(ctx, done)
}

func (m *turnManager) superviseLeg(ctx context.Context, laneDone <-chan struct{}) string {
	select {
	case <-ctx.Done():
		return turnReasonOwnerClosed
	case <-laneDone:
		return turnReasonLaneLost
	}
}

func (m *turnManager) abortUnsafeSession(outcome v2peer.ReceiverAttemptOutcome) {
	if m.owner != nil && m.owner.cancel != nil {
		m.owner.pathFinished(resultFromAttemptOutcome(outcome, m.owner.ctx.Err() != nil))
	}
}

func (m *turnManager) tracePath(event string, grant p.TURNGrant, binding v2signal.Binding, lane session.LaneIdentity, reason string) {
	if !m.trace.Sink.Enabled() {
		return
	}
	fields := diag.Fields{"grant_id": diag.Identity(grant.GrantID[:]), "peer_path_id": diag.Identity(binding.PeerPathID[:]), "attempt_sequence": diag.Uint(binding.AttemptSequence)}
	if lane.ID != 0 {
		fields["lane_id"] = diag.Uint(uint64(lane.ID))
		fields["lane_epoch"] = diag.Uint(uint64(lane.Epoch))
	}
	if reason != "" {
		fields["reason"] = diag.Text(reason)
	}
	m.trace.Event(event, grant.ServiceID, fields)
}
